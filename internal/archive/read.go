package archive

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/marcboeker/go-duckdb/v2"
)

// Source locates the archived objects of one storage so a purge or a restore
// can read them back. Exactly one of LocalDir and S3 is set.
type Source struct {
	LocalDir string
	S3       *S3Source
}

// S3Source is the S3-compatible settings DuckDB's httpfs needs.
type S3Source struct {
	Bucket    string
	Region    string
	Endpoint  string
	AccessKey string
	SecretKey string
	Prefix    string
	PathStyle bool
	UseSSL    bool
	SkipTLS   bool
}

// Reader reads parquet objects of one storage. It holds a single DuckDB
// session, so a purge that walks a hundred batches installs httpfs once.
type Reader struct {
	db  *sql.DB
	src Source
}

func OpenReader(ctx context.Context, src Source) (*Reader, error) {
	connector, err := duckdb.NewConnector("", nil)
	if err != nil {
		return nil, err
	}
	reader := &Reader{db: sql.OpenDB(connector), src: src}
	if src.S3 != nil {
		if err := configureS3(ctx, reader.db, *src.S3); err != nil {
			reader.Close()
			return nil, err
		}
	}
	return reader, nil
}

func (r *Reader) Close() error {
	if r == nil || r.db == nil {
		return nil
	}
	return r.db.Close()
}

// Path is where DuckDB reads one object key of this storage.
func (r *Reader) Path(key string) (string, error) {
	if strings.Contains(key, "'") {
		return "", fmt.Errorf("object key %q is not readable", key)
	}
	if r.src.S3 != nil {
		if r.src.S3.Bucket == "" {
			return "", fmt.Errorf("the storage has no bucket")
		}
		return "s3://" + r.src.S3.Bucket + "/" + PrefixedKey(r.src.S3.Prefix, key), nil
	}
	if r.src.LocalDir == "" {
		return "", fmt.Errorf("the storage has no directory")
	}
	return filepath.Join(r.src.LocalDir, filepath.FromSlash(key)), nil
}

// RowStream is the rows of one parquet object, in the object's column order.
type RowStream struct {
	rows    *sql.Rows
	columns []string
}

func (r *Reader) Rows(ctx context.Context, key string) (*RowStream, error) {
	path, err := r.Path(key)
	if err != nil {
		return nil, err
	}
	rows, err := r.db.QueryContext(ctx, "SELECT * FROM read_parquet("+sqlString(path)+")")
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", key, err)
	}
	columns, err := rows.Columns()
	if err != nil {
		rows.Close()
		return nil, err
	}
	return &RowStream{rows: rows, columns: columns}, nil
}

func (s *RowStream) Columns() []string { return s.columns }

// Next fills dest with the next row and returns io.EOF at the end.
func (s *RowStream) Next(dest []any) error {
	if !s.rows.Next() {
		if err := s.rows.Err(); err != nil {
			return err
		}
		return io.EOF
	}
	if len(dest) != len(s.columns) {
		return fmt.Errorf("row has %d columns, the archive object has %d", len(dest), len(s.columns))
	}
	ptrs := make([]any, len(dest))
	for i := range dest {
		ptrs[i] = &dest[i]
	}
	if err := s.rows.Scan(ptrs...); err != nil {
		return err
	}
	for i, value := range dest {
		if raw, ok := value.([]byte); ok {
			dest[i] = append([]byte(nil), raw...)
		}
	}
	return nil
}

func (s *RowStream) Close() error { return s.rows.Close() }

func configureS3(ctx context.Context, db *sql.DB, src S3Source) error {
	if _, err := db.ExecContext(ctx, "INSTALL httpfs"); err != nil {
		return fmt.Errorf("duckdb httpfs install: %w", err)
	}
	if _, err := db.ExecContext(ctx, "LOAD httpfs"); err != nil {
		return fmt.Errorf("duckdb httpfs load: %w", err)
	}
	endpoint := strings.TrimPrefix(strings.TrimPrefix(src.Endpoint, "https://"), "http://")
	endpoint = strings.TrimRight(endpoint, "/")
	region := src.Region
	if region == "" {
		region = "us-east-1"
	}
	style := "vhost"
	if src.PathStyle {
		style = "path"
	}
	ssl := "true"
	if !src.UseSSL {
		ssl = "false"
	}
	settings := []string{
		"SET s3_region=" + sqlString(region),
		"SET s3_endpoint=" + sqlString(endpoint),
		"SET s3_access_key_id=" + sqlString(src.AccessKey),
		"SET s3_secret_access_key=" + sqlString(src.SecretKey),
		"SET s3_url_style=" + sqlString(style),
		"SET s3_use_ssl=" + ssl,
	}
	if src.SkipTLS {
		settings = append(settings, "SET enable_server_cert_verification=false")
	}
	for _, statement := range settings {
		if _, err := db.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	return nil
}

func sqlString(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}
