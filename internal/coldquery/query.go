// Package coldquery runs a SELECT against archived parquet through an in-memory
// DuckDB. For Qiniu and other S3 stores, httpfs reads only the row groups the
// filter needs. The parquet path is built from checked identifiers; the user's
// text is only the WHERE predicate.
package coldquery

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/marcboeker/go-duckdb/v2"

	"dmsx/internal/archive"
	"dmsx/internal/scratch"
	"dmsx/internal/sqlident"
)

const defaultMemoryLimitBytes = 512 << 20

type Request struct {
	Database string
	Table    string
	Where    string
	Limit    int
	// LocalGlob is a filesystem glob. When it is set, S3 is not contacted.
	LocalGlob string
	Bucket    string
	Region    string
	Endpoint  string
	AccessKey string
	SecretKey string
	PathStyle bool
	UseSSL    bool
	SkipTLS   bool
	Prefix    string
	// StagingDir holds DuckDB spill files. Empty uses the shared scratch root
	// (<DMSX_DATA>/.staging); it never falls back to the system temp directory.
	StagingDir string
	// MemoryLimitBytes caps DuckDB memory for this query. Zero uses
	// DMSX_COLDQUERY_MEMORY_MB, then the 512 MiB default.
	MemoryLimitBytes int64
}

type Row map[string]any

func Query(ctx context.Context, req Request) ([]Row, error) {
	if req.Limit <= 0 || req.Limit > 100 {
		req.Limit = 100
	}
	var predicate sqlident.Predicate
	if strings.TrimSpace(req.Where) != "" {
		parsed, err := sqlident.ParsePredicate(req.Where)
		if err != nil {
			return nil, err
		}
		predicate = parsed
	}
	glob, err := sourceGlob(req)
	if err != nil {
		return nil, err
	}
	db, limitBytes, tempDir, err := openConfigured(ctx, req)
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tempDir)
	defer db.Close()
	if req.LocalGlob == "" {
		if err := configureS3(ctx, db, req); err != nil {
			return nil, err
		}
	}
	statement := "SELECT * FROM read_parquet(" + sqlString(glob) + ")"
	if !predicate.Empty() {
		statement += " WHERE " + predicate.ANSI()
	}
	statement += fmt.Sprintf(" LIMIT %d", req.Limit)
	rows, err := db.QueryContext(ctx, statement)
	if err != nil {
		return nil, explainMemoryError(err, limitBytes)
	}
	defer rows.Close()
	names, err := rows.Columns()
	if err != nil {
		return nil, explainMemoryError(err, limitBytes)
	}
	var out []Row
	for rows.Next() {
		values := make([]any, len(names))
		ptrs := make([]any, len(names))
		for i := range values {
			ptrs[i] = &values[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, explainMemoryError(err, limitBytes)
		}
		row := Row{}
		for i, name := range names {
			row[name] = normalize(values[i])
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, explainMemoryError(err, limitBytes)
	}
	return out, nil
}

// openConfigured opens the in-memory DuckDB with the memory cap and a staging
// directory already fixed. Each query gets its own child directory under the
// staging root: DuckDB names its spill files per operation (DEFAULT, S32K, ...),
// so two concurrent queries sharing one directory would collide.
func openConfigured(ctx context.Context, req Request) (*sql.DB, int64, string, error) {
	stagingRoot, err := resolveStagingDir(req)
	if err != nil {
		return nil, 0, "", err
	}
	if err := os.MkdirAll(stagingRoot, 0o750); err != nil {
		return nil, 0, "", fmt.Errorf("prepare cold query staging directory %s: %w", stagingRoot, err)
	}
	tempDir, err := os.MkdirTemp(stagingRoot, "coldquery-*")
	if err != nil {
		return nil, 0, "", fmt.Errorf("create cold query staging directory: %w", err)
	}
	limitBytes := resolveMemoryLimit(req)
	connector, err := duckdb.NewConnector("", nil)
	if err != nil {
		os.RemoveAll(tempDir)
		return nil, 0, "", err
	}
	db := sql.OpenDB(connector)
	if err := configureLimits(ctx, db, tempDir, limitBytes); err != nil {
		db.Close()
		os.RemoveAll(tempDir)
		return nil, 0, "", err
	}
	return db, limitBytes, tempDir, nil
}

// resolveStagingDir puts every DuckDB spill file under the shared scratch
// root (<DMSX_DATA>/.staging), never in the system temporary directory. An
// explicit StagingDir overrides the root; without either the query refuses to
// run rather than guessing a path outside the data directory.
func resolveStagingDir(req Request) (string, error) {
	dir := strings.TrimSpace(req.StagingDir)
	if dir == "" {
		dir = strings.TrimSpace(scratch.Root())
		if dir == "" {
			return "", fmt.Errorf("cold query staging directory is not configured: the scratch root is not set")
		}
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("cold query staging directory: %w", err)
	}
	return abs, nil
}

func resolveMemoryLimit(req Request) int64 {
	if req.MemoryLimitBytes > 0 {
		return req.MemoryLimitBytes
	}
	if raw := strings.TrimSpace(os.Getenv("DMSX_COLDQUERY_MEMORY_MB")); raw != "" {
		if mb, err := strconv.ParseInt(raw, 10, 64); err == nil && mb > 0 {
			return mb << 20
		}
	}
	return defaultMemoryLimitBytes
}

func memorySetting(bytes int64) string {
	mb := (bytes + (1 << 20) - 1) >> 20
	if mb < 1 {
		mb = 1
	}
	return fmt.Sprintf("%dMB", mb)
}

func configureLimits(ctx context.Context, db *sql.DB, stagingDir string, limitBytes int64) error {
	for _, statement := range []string{
		"SET temp_directory=" + sqlString(stagingDir),
		"SET memory_limit=" + sqlString(memorySetting(limitBytes)),
	} {
		if _, err := db.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("configure cold query limits: %w", err)
		}
	}
	return nil
}

func explainMemoryError(err error, limitBytes int64) error {
	if err == nil {
		return nil
	}
	text := strings.ToLower(err.Error())
	if strings.Contains(text, "out of memory") ||
		strings.Contains(text, "memory limit") ||
		strings.Contains(text, "failed to allocate") {
		return fmt.Errorf("cold query exceeded the memory limit of %s: %w", memorySetting(limitBytes), err)
	}
	return err
}

func sourceGlob(req Request) (string, error) {
	if req.LocalGlob != "" {
		return req.LocalGlob, nil
	}
	if req.Bucket == "" {
		return "", fmt.Errorf("cold query needs an S3 or Qiniu bucket, or a local archive directory")
	}
	suffix, err := archive.Glob(req.Database, req.Table)
	if err != nil {
		return "", err
	}
	return "s3://" + req.Bucket + "/" + archive.PrefixedKey(req.Prefix, suffix), nil
}

func configureS3(ctx context.Context, db *sql.DB, req Request) error {
	if _, err := db.ExecContext(ctx, "INSTALL httpfs"); err != nil {
		return fmt.Errorf("duckdb httpfs install: %w", err)
	}
	if _, err := db.ExecContext(ctx, "LOAD httpfs"); err != nil {
		return fmt.Errorf("duckdb httpfs load: %w", err)
	}
	for _, statement := range s3Statements(req) {
		if _, err := db.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	return nil
}

func s3Statements(req Request) []string {
	endpoint := strings.TrimPrefix(strings.TrimPrefix(req.Endpoint, "https://"), "http://")
	endpoint = strings.TrimRight(endpoint, "/")
	region := req.Region
	if region == "" {
		region = "us-east-1"
	}
	style := "vhost"
	if req.PathStyle {
		style = "path"
	}
	ssl := "true"
	if !req.UseSSL {
		ssl = "false"
	}
	settings := []string{
		"SET s3_region=" + sqlString(region),
		"SET s3_endpoint=" + sqlString(endpoint),
		"SET s3_access_key_id=" + sqlString(req.AccessKey),
		"SET s3_secret_access_key=" + sqlString(req.SecretKey),
		"SET s3_url_style=" + sqlString(style),
		"SET s3_use_ssl=" + ssl,
	}
	if req.SkipTLS {
		settings = append(settings, "SET enable_server_cert_verification=false")
	}
	return settings
}

func sqlString(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}

func normalize(value any) any {
	switch v := value.(type) {
	case []byte:
		return string(v)
	default:
		return v
	}
}
