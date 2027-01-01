package config

import (
	"fmt"
	"path"
	"strings"
)

// The values of the setting repo-type.
const (
	RepoLocal = "local" // a folder
	RepoS3    = "s3"    // a bucket
	RepoSFTP  = "sftp"  // a folder on an SFTP server
)

// checkRepoType checks that the settings of a repository are those of its type,
// and sets the default of repo-path, which depends on it. from has where each
// setting comes from.
func checkRepoType(values, from map[string]string) error {
	for _, s := range settings() {
		for _, other := range []string{RepoS3, RepoSFTP} {
			if source, ok := from[s.name]; ok && values[repoType] != other && strings.HasPrefix(s.name, "repo-"+other+"-") {
				return fmt.Errorf("%s: it needs repo-type %s", source, other)
			}
		}
	}
	source, given := from[repoPath]
	switch values[repoType] {
	case RepoS3:
		if !given {
			values[repoPath] = "/"
		}
	case RepoSFTP:
		if !given {
			delete(values, repoPath) // the default is a folder of this host
		} else if !path.IsAbs(values[repoPath]) {
			return fmt.Errorf("%s: must be an absolute path with repo-type sftp, not %q", source, values[repoPath])
		}
	}
	return nil
}
