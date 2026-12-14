package filebackup

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"dmsx/internal/storage"
)

// Repo is where one plan's snapshots live.
type Repo struct {
	// Location is the RESTIC_REPOSITORY value.
	Location string
	// Env holds the backend credentials restic reads from its environment.
	// They never reach an argument, so `ps` cannot show them.
	Env []string
	// InsecureTLS accepts a backend certificate that is not trusted.
	InsecureTLS bool
	// LocalPath is the directory of a LOCAL repository, so a caller can
	// measure it. It is empty for a repository on a remote backend.
	LocalPath string
}

// RepoFor names the repository of one plan inside a storage row.
//
// Each plan owns the directory subdir of the storage, so a retention run on
// one plan cannot forget another plan's snapshots.
//
// LOCAL, S3, QINIU, OSS and GCS are repository backends here. The rest of the
// storage types are not: restic has no client for them, and pretending
// otherwise would fail on the first upload.
func RepoFor(kind string, settings json.RawMessage, subdir string) (Repo, error) {
	if strings.TrimSpace(subdir) == "" {
		return Repo{}, fmt.Errorf("a repository needs a directory")
	}
	switch strings.ToUpper(kind) {
	case storage.TypeLocal:
		var local struct {
			Path string `json:"path"`
		}
		if err := json.Unmarshal(settings, &local); err != nil {
			return Repo{}, err
		}
		if strings.TrimSpace(local.Path) == "" {
			return Repo{}, fmt.Errorf("the storage path is required")
		}
		root, err := filepath.Abs(local.Path)
		if err != nil {
			return Repo{}, err
		}
		dir := filepath.Join(root, filepath.FromSlash(subdir))
		return Repo{Location: dir, LocalPath: dir}, nil
	case storage.TypeS3, storage.TypeQiniu, storage.TypeOSS, storage.TypeGCS:
		s3, err := storage.S3SettingsFor(kind, settings)
		if err != nil {
			return Repo{}, err
		}
		if s3.Bucket == "" {
			return Repo{}, fmt.Errorf("the storage bucket is required")
		}
		endpoint := strings.TrimSuffix(strings.TrimSpace(s3.Endpoint), "/")
		if endpoint == "" {
			endpoint = "https://s3.amazonaws.com"
			if s3.Region != "" && s3.Region != "us-east-1" {
				endpoint = "https://s3." + s3.Region + ".amazonaws.com"
			}
		}
		if !strings.Contains(endpoint, "://") {
			endpoint = "https://" + endpoint
		}
		parts := []string{endpoint, s3.Bucket}
		if prefix := strings.Trim(s3.Prefix, "/"); prefix != "" {
			parts = append(parts, prefix)
		}
		parts = append(parts, strings.Trim(subdir, "/"))
		env := []string{}
		if s3.AccessKey != "" {
			env = append(env, "AWS_ACCESS_KEY_ID="+s3.AccessKey)
		}
		if s3.SecretKey != "" {
			env = append(env, "AWS_SECRET_ACCESS_KEY="+s3.SecretKey)
		}
		if s3.Region != "" {
			env = append(env, "AWS_DEFAULT_REGION="+s3.Region)
		}
		return Repo{Location: "s3:" + strings.Join(parts, "/"), Env: env, InsecureTLS: s3.SkipTLS}, nil
	default:
		return Repo{}, fmt.Errorf("%s storage cannot hold a file backup repository; use a local directory, S3, Qiniu, OSS or a GCS bucket", kind)
	}
}
