package config

import (
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
)

// The values of the setting repo-type.
const (
	RepoLocal = "local" // a folder
	RepoS3    = "s3"    // a bucket
)

// S3 holds the settings of a repository in a bucket.
type S3 struct {
	Bucket    string
	Endpoint  string // empty: that of Amazon S3 for the region
	Region    string
	URIStyle  string // s3.HostStyle or s3.PathStyle
	Key       Secret
	KeySecret Secret
	CAFile    string // empty: the CAs of the system
	VerifyTLS bool
}

// logAttrs returns the settings to log, without the keys.
func (s *S3) logAttrs() []slog.Attr {
	return []slog.Attr{
		slog.String(s3Bucket, s.Bucket),
		slog.String(s3Endpoint, s.Endpoint),
		slog.String(s3Region, s.Region),
		slog.String(s3URIStyle, s.URIStyle),
		slog.String(s3CAFile, s.CAFile),
		slog.Bool(s3VerifyTLS, s.VerifyTLS),
	}
}

func buildS3(values map[string]string) *S3 {
	return &S3{
		Bucket: values[s3Bucket], Endpoint: values[s3Endpoint], Region: values[s3Region], URIStyle: values[s3URIStyle],
		Key: Secret(values[s3Key]), KeySecret: Secret(values[s3KeySecret]),
		CAFile: values[s3CAFile], VerifyTLS: values[s3VerifyTLS] == "true",
	}
}

// checkRepoType checks that the settings of a repository are those of its type,
// and sets the default of repo-path, which depends on it. from has where each
// setting comes from.
func checkRepoType(values, from map[string]string) error {
	if values[repoType] == RepoS3 {
		if _, ok := from[repoPath]; !ok {
			values[repoPath] = "/"
		}
		return nil
	}
	for _, s := range settings() {
		if source, ok := from[s.name]; ok && strings.HasPrefix(s.name, "repo-s3-") {
			return fmt.Errorf("%s: it needs repo-type s3", source)
		}
	}
	return nil
}

var (
	bucketName = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	regionName = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
)

func checkBucket(s string) error {
	if !bucketName.MatchString(s) {
		return errors.New("must be the name of a bucket: 3 to 63 lowercase letters, digits, '.' and '-'")
	}
	return nil
}

func checkRegion(s string) error {
	if !regionName.MatchString(s) {
		return errors.New("must be the name of a region, such as us-east-1")
	}
	return nil
}
