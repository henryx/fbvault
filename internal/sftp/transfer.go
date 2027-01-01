package sftp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"

	"github.com/pkg/sftp"
)

// The methods of this file, but Upload and Rename, try again if the connection
// is lost.

// ReadDir returns the names of the files and of the folders in a folder.
func (c *Client) ReadDir(ctx context.Context, folder string) (files, folders []string, err error) {
	entries, err := again(ctx, c, func(s *sftp.Client) ([]os.FileInfo, error) { return s.ReadDir(folder) })
	for _, e := range entries {
		if e.IsDir() {
			folders = append(folders, e.Name())
		} else {
			files = append(files, e.Name())
		}
	}
	return files, folders, err
}

// Read returns the content of a small file.
func (c *Client) Read(ctx context.Context, name string) ([]byte, error) {
	return again(ctx, c, func(s *sftp.Client) ([]byte, error) { return readFile(s, name) })
}

// Exists tells whether there is a file or a folder.
func (c *Client) Exists(ctx context.Context, name string) (bool, error) {
	_, err := again(ctx, c, func(s *sftp.Client) (os.FileInfo, error) { return s.Stat(name) })
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// Replace writes a small file so that a reader finds the old content or the new
// one, also after a crash of the server.
func (c *Client) Replace(ctx context.Context, name string, data []byte) error {
	return c.runAgain(ctx, func(s *sftp.Client) error {
		temporary := path.Join(path.Dir(name), "."+path.Base(name))
		f, err := s.OpenFile(temporary, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
		if err != nil {
			return err
		}
		_, err = f.Write(data)
		if err == nil {
			err = f.Sync()
		}
		if err := errors.Join(err, f.Close()); err != nil {
			return err
		}
		return s.PosixRename(temporary, name)
	})
}

// MakeFolder is MkdirAll that tries again.
func (c *Client) MakeFolder(ctx context.Context, folder string) error {
	return c.runAgain(ctx, func(s *sftp.Client) error { return s.MkdirAll(folder) })
}

// RemoveAll deletes a file or a folder with what it has. It is not an error if
// there is none.
func (c *Client) RemoveAll(ctx context.Context, name string) error {
	return c.runAgain(ctx, func(s *sftp.Client) error {
		info, err := s.Lstat(name)
		if err == nil && info.IsDir() {
			err = s.RemoveAll(name)
		} else if err == nil {
			err = s.Remove(name)
		}
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	})
}

// RemoveFolder deletes a folder, which must be empty.
func (c *Client) RemoveFolder(ctx context.Context, folder string) error {
	return c.runAgain(ctx, func(s *sftp.Client) error { return s.RemoveDirectory(folder) })
}

// Rename renames a file or a folder.
func (c *Client) Rename(ctx context.Context, from, to string) error {
	err := c.run(ctx, func(s *sftp.Client) error { return s.PosixRename(from, to) })
	if !lost(err) {
		return err
	}
	// It may have been done, and only the answer lost.
	there, existsErr := c.Exists(ctx, from)
	if existsErr != nil {
		return errors.Join(err, existsErr)
	}
	if there {
		return c.run(ctx, func(s *sftp.Client) error { return s.PosixRename(from, to) })
	}
	done, existsErr := c.Exists(ctx, to)
	if done {
		return nil
	}
	return errors.Join(err, existsErr)
}

// Upload writes a new file with the content of a reader. If it fails, the file
// may have a part of it. If ctx ends, src may still be read for a while.
func (c *Client) Upload(ctx context.Context, name string, src io.Reader) error {
	return c.run(ctx, func(s *sftp.Client) error {
		f, err := s.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
		if err != nil {
			return err
		}
		// Many requests at once: otherwise the latency limits the speed.
		_, err = f.ReadFromWithConcurrency(src, 0)
		if err == nil {
			err = f.Sync()
		}
		return errors.Join(err, f.Close())
	})
}

// progress counts what it writes, and keeps the error of its writer.
type progress struct {
	dst     io.Writer
	written int64
	err     error
}

func (p *progress) Write(data []byte) (int, error) {
	n, err := p.dst.Write(data)
	p.written += int64(n)
	if err != nil {
		p.err = err
	}
	return n, err
}

// Open returns a reader of a file, whose content must not change. If the
// connection is lost, the reader goes on from there with another, as long as
// each brings some data. The caller must close it.
func (c *Client) Open(ctx context.Context, name string) (io.ReadCloser, error) {
	size, err := again(ctx, c, func(s *sftp.Client) (int64, error) {
		info, err := s.Stat(name)
		if err != nil {
			return 0, err
		}
		return info.Size(), nil
	})
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	r, w := io.Pipe()
	// It ends at the end of the file, or when the reader is closed.
	go func() {
		defer cancel()
		_ = w.CloseWithError(c.download(ctx, name, size, w)) // it returns no error
	}()
	return &download{r, cancel}, nil
}

type download struct {
	*io.PipeReader
	cancel context.CancelFunc
}

func (d *download) Close() error {
	d.cancel()
	return d.PipeReader.Close()
}

func (c *Client) download(ctx context.Context, name string, size int64, dst io.Writer) error {
	var done int64
	for failed := 0; ; {
		// Each attempt has its own: after ctx ends, the last may still run.
		written, err := do(ctx, c, func(s *sftp.Client) (_ int64, err error) {
			f, err := s.Open(name)
			if err != nil {
				return 0, err
			}
			defer func() { err = errors.Join(err, f.Close()) }()
			if _, err := f.Seek(done, io.SeekStart); err != nil {
				return 0, err
			}
			part := &progress{dst: dst}
			if _, err := f.WriteTo(part); err != nil && part.err == nil {
				return 0, partError{part.written, err}
			}
			return part.written, part.err
		})
		var part partError
		if errors.As(err, &part) {
			written = part.written
		}
		if done += written; err == nil {
			if done != size {
				return fmt.Errorf("SFTP server %s: the file has %d bytes, not %d", c.address, done, size)
			}
			return nil
		}
		if failed++; written > 0 {
			failed = 1
		}
		if !lost(err) || failed == attempts || !pause(ctx, failed-1) {
			return err
		}
	}
}

// partError is an error after a part of a file.
type partError struct {
	written int64
	error
}

func (e partError) Unwrap() error { return e.error }

func (c *Client) runAgain(ctx context.Context, request func(*sftp.Client) error) error {
	_, err := again(ctx, c, func(s *sftp.Client) (struct{}, error) { return struct{}{}, request(s) })
	return err
}
