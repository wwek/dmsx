package engine

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

func dumpMongo(ctx context.Context, src Source, output io.Writer) (Format, error) {
	cfg, err := writeMongoConfig(src, false)
	if err != nil {
		return Format{}, err
	}
	defer cfg.remove()
	args := mongoDumpArgs(src, cfg)
	if err := run(ctx, "mongodump", args, nil, nil, output); err != nil {
		return Format{}, fmt.Errorf("mongodump: %s", redact(redact(err.Error(), src.Password), mongoURI(src, false)))
	}
	return Format{Name: "mongo-archive", Extension: ".archive.gz", CompressInPipeline: false}, nil
}

func restoreMongo(ctx context.Context, src Source, input io.Reader) error {
	gz, source, prefix, err := readMongoArchiveSource(input)
	if err != nil {
		return err
	}
	defer gz.Close()
	cfg, err := writeMongoConfig(src, true)
	if err != nil {
		return err
	}
	defer cfg.remove()
	args := mongoRestoreArgs(cfg, source, src.Database)
	stdin := io.MultiReader(bytes.NewReader(prefix), gz)
	if err := run(ctx, "mongorestore", args, nil, stdin, io.Discard); err != nil {
		return fmt.Errorf("mongorestore: %s", redact(redact(err.Error(), src.Password), mongoURI(src, true)))
	}
	return nil
}

// mongoDumpArgs are the arguments for one mongodump run. The archive goes to
// stdout as one gzip stream, and the credentials stay in a 0600 config file.
func mongoDumpArgs(src Source, cfg *mongoConfig) []string {
	args := []string{cfg.arg(), "--archive", "--gzip"}
	for _, name := range src.ExcludeTables {
		args = append(args, "--excludeCollection="+name)
	}
	parallel := src.Parallel
	if parallel < 1 {
		parallel = 1
	}
	if parallel > 16 {
		parallel = 16
	}
	if parallel > 1 {
		args = append(args, "--numParallelCollections="+strconv.Itoa(parallel))
	}
	return args
}

// mongoRestoreArgs are the arguments for one mongorestore run. mongorestore
// reads the uncompressed archive from stdin. The source database comes from
// the archive prelude, and a different target database is a namespace rename:
// a database in the URI would activate the legacy --db filter and restore
// nothing into the new database.
func mongoRestoreArgs(cfg *mongoConfig, source, target string) []string {
	args := []string{cfg.arg(), "--archive", "--drop"}
	if source != "" && source != target {
		args = append(args, "--nsFrom="+source+".*", "--nsTo="+target+".*")
	}
	return args
}

func mongoURI(src Source, authOnly bool) string {
	user := url.QueryEscape(src.User)
	password := url.QueryEscape(src.Password)
	base := "mongodb://" + user + ":" + password + "@" + src.Host + ":" + strconv.Itoa(src.Port)
	if authOnly {
		return base + "/?authSource=" + url.QueryEscape(src.Database)
	}
	return base + "/" + url.PathEscape(src.Database)
}

// mongoConfig is a mode 0600 YAML file holding the connection URI. Like the
// MySQL client file it keeps the password out of the process arguments.
type mongoConfig struct{ dir string }

func writeMongoConfig(src Source, authOnly bool) (*mongoConfig, error) {
	dir, err := os.MkdirTemp("", "dmsx-mongo-*")
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	uri := strings.ReplaceAll(mongoURI(src, authOnly), `\`, `\\`)
	uri = strings.ReplaceAll(uri, `"`, `\"`)
	body := "uri: \"" + uri + "\"\n"
	if err := os.WriteFile(filepath.Join(dir, "connection.yml"), []byte(body), 0o600); err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	return &mongoConfig{dir: dir}, nil
}

func (c *mongoConfig) arg() string { return "--config=" + filepath.Join(c.dir, "connection.yml") }

func (c *mongoConfig) remove() { os.RemoveAll(c.dir) }

func PingMongo(ctx context.Context, src Source) error {
	cfg, err := writeMongoConfig(src, false)
	if err != nil {
		return err
	}
	defer cfg.remove()
	args := append(mongoDumpArgs(src, cfg), "--collection=__dmsx_connection_probe__")
	if err := run(ctx, "mongodump", args, nil, nil, io.Discard); err != nil {
		return fmt.Errorf("mongodump: %s", redact(redact(err.Error(), src.Password), mongoURI(src, false)))
	}
	return nil
}

// runMongosh runs a script with mongosh --nodb and returns its stdout. A
// script that signs in itself keeps both passwords out of the process list.
func runMongosh(ctx context.Context, script string) (string, error) {
	var stdout strings.Builder
	if _, err := runCapture(ctx, "mongosh", []string{"--nodb", "--quiet"}, nil, strings.NewReader(script), &stdout, 16<<10); err != nil {
		return stdout.String(), fmt.Errorf("mongosh: %w", err)
	}
	return stdout.String(), nil
}
