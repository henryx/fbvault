package repo

import (
	"errors"
	"fmt"
	"net/url"
	"path"
	"strings"
)

// Damaged is a file of the repository, the description of a backup or the
// record of a job, that can't be used.
type Damaged struct {
	Database string // empty for a job
	ID       string // of the backup; empty for a job
	Path     string
	Err      error
}

// DamagedError is the error of a method that found damaged files. The method
// returns the rest of what it read with it.
type DamagedError struct {
	Files []Damaged // at least one
}

func (e *DamagedError) Error() string {
	files := make([]string, 0, len(e.Files))
	for _, d := range e.Files {
		files = append(files, fmt.Sprintf("%s: %v", d.Path, d.Err))
	}
	return "damaged in the repository: " + strings.Join(files, "; ")
}

// DamagedIn returns the damaged files that an error tells about, or nil if it
// is another error.
func DamagedIn(err error) []Damaged {
	if damaged, ok := errors.AsType[*DamagedError](err); ok {
		return damaged.Files
	}
	return nil
}

// damagedError returns nil if there are no damaged files.
func damagedError(files []Damaged) error {
	if len(files) == 0 {
		return nil
	}
	return &DamagedError{Files: files}
}

func (r *Repo) damagedBackup(folder, id string, err error) Damaged {
	name := path.Base(folder)
	database, unescapeErr := url.PathUnescape(name) // the reverse of folderName
	if unescapeErr != nil {
		database = name // not a folder of FBVault
	}
	return Damaged{Database: database, ID: id, Path: r.store.location(path.Join(folder, id, infoFile)), Err: err}
}
