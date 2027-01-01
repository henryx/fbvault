package repo

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"strings"
	"sync"
	"time"

	"fbvault/internal/s3"
	"fbvault/internal/storage"
)

const (
	// folderMark is an empty object that stands for a folder: a bucket has none.
	folderMark = ".folder"
	// cleanLimit is how long the deletion of an incomplete backup may take after
	// a cancellation.
	cleanLimit = time.Minute
	// readers is how many descriptions of backups are read together.
	readers = 8
)

// ErrUnreadable means that the data of a backup could not be read, for a reason
// that tells nothing of the backup: the connection was lost, or the S3 server
// refused.
var ErrUnreadable = errors.New("the data can't be read from the bucket")

// bucket is what a bucketStore needs of an S3 client.
type bucket interface {
	Put(ctx context.Context, key string, data []byte, condition s3.Condition) (etag string, err error)
	Get(ctx context.Context, key string) ([]byte, s3.Object, error)
	Open(ctx context.Context, key string) (io.ReadCloser, s3.Object, error)
	Delete(ctx context.Context, key string, condition s3.Condition) error
	List(ctx context.Context, prefix, delimiter string) (keys, folders []string, err error)
	Upload(ctx context.Context, key string, src io.Reader) error
	AbortUploads(ctx context.Context, prefix string) error
	URL(key string) string
}

// bucketStore is a store in a bucket. There is no rename: a backup is complete
// when it has its description, which is written last and deleted first.
type bucketStore struct {
	bucket bucket
	prefix string // empty, or with a '/' at the end
}

func newBucketStore(b bucket, prefix string) bucketStore {
	if prefix = strings.Trim(prefix, "/"); prefix != "" {
		prefix += "/"
	}
	return bucketStore{b, prefix}
}

func (s bucketStore) key(path string) string { return s.prefix + path }

func (s bucketStore) location(path string) string { return s.bucket.URL(s.key(path)) }

func (s bucketStore) list(ctx context.Context, folder string) (files, folders []string, err error) {
	prefix := s.key(folder) + "/"
	keys, prefixes, err := s.bucket.List(ctx, prefix, "/")
	if err != nil {
		return nil, nil, err
	}
	for _, key := range keys {
		if name := strings.TrimPrefix(key, prefix); name != "" && name != folderMark {
			files = append(files, name)
		}
	}
	for _, p := range prefixes {
		folders = append(folders, strings.TrimSuffix(strings.TrimPrefix(p, prefix), "/"))
	}
	return files, folders, nil
}

func (s bucketStore) read(ctx context.Context, path string) ([]byte, error) {
	data, _, err := s.bucket.Get(ctx, s.key(path))
	return data, err
}

func (s bucketStore) replace(ctx context.Context, path string, data []byte) error {
	_, err := s.bucket.Put(ctx, s.key(path), data, s3.Condition{})
	return err
}

func (s bucketStore) remove(ctx context.Context, path string) error {
	err := s.bucket.Delete(ctx, s.key(path), s3.Condition{})
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

func (s bucketStore) createFolder(ctx context.Context, path string) error {
	return s.replace(ctx, path+"/"+folderMark, nil)
}

func (s bucketStore) exists(ctx context.Context, path string) (bool, error) {
	_, err := s.read(ctx, path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func (s bucketStore) folderExists(ctx context.Context, path string) (bool, error) {
	return s.exists(ctx, path+"/"+folderMark)
}

func (s bucketStore) backupExists(ctx context.Context, folder, id string) (bool, error) {
	return s.exists(ctx, path.Join(folder, id, infoFile))
}

func (s bucketStore) descriptions(ctx context.Context, folder string) ([]description, error) {
	_, ids, err := s.list(ctx, folder)
	if err != nil {
		return nil, err
	}
	results := make([]description, len(ids))
	next := make(chan int)
	var wg sync.WaitGroup
	// They end when next is closed.
	for range min(readers, len(ids)) {
		wg.Go(func() {
			for i := range next {
				data, err := s.read(ctx, path.Join(folder, ids[i], infoFile))
				results[i] = description{id: ids[i], data: data, err: err}
			}
		})
	}
	for i := range ids {
		next <- i
	}
	close(next)
	wg.Wait()
	var found []description
	for _, d := range results {
		if errors.Is(d.err, fs.ErrNotExist) {
			continue // it is being stored or deleted, or a killed command left it
		}
		if d.err != nil {
			return nil, fmt.Errorf("read the backup %s: %w", d.id, d.err)
		}
		found = append(found, d)
	}
	return found, nil
}

func (s bucketStore) add(ctx context.Context, folder string, b *Backup, compressType string, src io.Reader, describe func() ([]byte, error)) (err error) {
	if err := s.clean(ctx, folder); err != nil {
		return fmt.Errorf("delete an incomplete backup: %w", err)
	}
	defer func() {
		if err != nil {
			cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanLimit)
			defer cancel()
			err = errors.Join(err, s.delete(cleanCtx, folder, b.ID))
		}
	}()
	name := storage.FileName(b.dataFile(), compressType)
	reader, writer := io.Pipe()
	var digest storage.Digest
	var encodeErr error
	encoded := make(chan struct{})
	// It ends when src does, or when the reader is closed below.
	go func() {
		defer close(encoded)
		digest, encodeErr = storage.Encode(ctx, writer, compressType, src)
		_ = writer.CloseWithError(encodeErr) // it returns no error
	}()
	err = s.bucket.Upload(ctx, s.key(path.Join(folder, b.ID, name)), reader)
	_ = reader.CloseWithError(errUploadEnded) // it returns no error
	<-encoded
	if encodeErr != nil && !errors.Is(encodeErr, errUploadEnded) {
		return encodeErr // the upload failed because of it
	}
	if err != nil {
		return err
	}
	b.File = storage.File{Name: name, CompressType: compressType, Size: digest.Size, StoredSize: digest.StoredSize, SHA256: digest.SHA256}
	info, err := describe()
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err // the lock may be lost
	}
	return s.replace(ctx, path.Join(folder, b.ID, infoFile), info)
}

var errUploadEnded = errors.New("the upload has ended")

// clean deletes the backups of a database without a description, and the parts
// of uploads, that a killed command left. The caller has the lock of the stanza.
func (s bucketStore) clean(ctx context.Context, folder string) error {
	prefix := s.key(folder) + "/"
	if err := s.bucket.AbortUploads(ctx, prefix); err != nil {
		return err
	}
	keys, _, err := s.bucket.List(ctx, prefix, "")
	if err != nil {
		return err
	}
	complete := make(map[string]bool)
	for _, key := range keys {
		if id, file, _ := strings.Cut(strings.TrimPrefix(key, prefix), "/"); file == infoFile {
			complete[id] = true
		}
	}
	for _, key := range keys {
		id, file, inFolder := strings.Cut(strings.TrimPrefix(key, prefix), "/")
		// Only the files of FBVault.
		if inFolder && !complete[id] && strings.HasPrefix(file, "database.") {
			if err := s.bucket.Delete(ctx, key, s3.Condition{}); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s bucketStore) delete(ctx context.Context, folder, id string) error {
	base := path.Join(folder, id)
	if err := s.remove(ctx, base+"/"+infoFile); err != nil {
		return err
	}
	keys, _, err := s.bucket.List(ctx, s.key(base)+"/", "")
	if err != nil {
		return err
	}
	for _, key := range keys {
		if err := s.bucket.Delete(ctx, key, s3.Condition{}); err != nil {
			return err
		}
	}
	return nil
}

func (s bucketStore) readData(ctx context.Context, folder string, b Backup, dst io.Writer) (err error) {
	file := path.Join(folder, b.ID, b.Name)
	body, _, err := s.bucket.Open(ctx, s.key(file))
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("open a stored file: %w", err)
	}
	if err != nil {
		return fmt.Errorf("open a stored file: %w: %w", ErrUnreadable, err)
	}
	defer func() { err = errors.Join(err, body.Close()) }()
	src := &failureReader{r: body}
	err = storage.Decode(ctx, src, b.File, dst)
	if src.err != nil {
		// Whatever Decode says of the part that arrived.
		err = fmt.Errorf("%w: %w", ErrUnreadable, src.err)
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", s.location(file), err)
	}
	return nil
}

// failureReader keeps the error of a reader, unless it is io.EOF.
type failureReader struct {
	r   io.Reader
	err error
}

func (f *failureReader) Read(p []byte) (int, error) {
	n, err := f.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		f.err = err
	}
	return n, err //nolint:wrapcheck // io.EOF must stay so
}
