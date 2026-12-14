package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// SchemaDigest is the structure of one database as it stood when dmsx read it.
// A backup records it next to the dump so a later run can prove which version
// of the structure that object holds, instead of inferring it.
type SchemaDigest struct {
	SHA256 string    `json:"sha256"`
	Tables int       `json:"tables"`
	ReadAt time.Time `json:"readAt"`
	Error  string    `json:"error,omitempty"`
}

// ReadSchemaDigest asks the server for every column of every table in the
// database and hashes the answer. Two readings differ exactly when the visible
// structure differs, which is the question a backup has to answer.
func ReadSchemaDigest(ctx context.Context, src Source) SchemaDigest {
	digest := SchemaDigest{ReadAt: time.Now().UTC()}
	switch src.Engine {
	case MySQL, MariaDB:
	default:
		digest.Error = "the schema digest reads MySQL and MariaDB"
		return digest
	}
	if src.Database == "" {
		digest.Error = "the schema digest needs a database"
		return digest
	}
	columns, err := queryMySQLText(ctx, src, fmt.Sprintf(
		`SELECT table_name, ordinal_position, column_name, column_type, is_nullable, IFNULL(column_default,'<null>'), extra, IFNULL(collation_name,'')
		   FROM information_schema.columns WHERE table_schema = %s
		  ORDER BY table_name, ordinal_position`, quoteLiteral(src.Database)))
	if err != nil {
		digest.Error = redact(err.Error(), src.Password)
		return digest
	}
	tables, err := queryMySQLText(ctx, src, fmt.Sprintf(
		`SELECT table_name, IFNULL(engine,''), IFNULL(row_format,''), IFNULL(table_collation,'')
		   FROM information_schema.tables WHERE table_schema = %s ORDER BY table_name`, quoteLiteral(src.Database)))
	if err != nil {
		digest.Error = redact(err.Error(), src.Password)
		return digest
	}
	sum := sha256.Sum256([]byte(tables + "\n" + columns))
	digest.SHA256 = hex.EncodeToString(sum[:])
	digest.Tables = countDistinctTables(tables)
	return digest
}

func countDistinctTables(rows string) int {
	seen := map[string]bool{}
	for _, line := range strings.Split(rows, "\n") {
		if line = strings.TrimSpace(line); line == "" {
			continue
		}
		seen[strings.SplitN(line, "\t", 2)[0]] = true
	}
	return len(seen)
}

// TableSum is the row count and checksum of one table at one moment, and which
// check produced it.
//
// Kind "table" is MySQL's CHECKSUM TABLE over every column. It only compares
// two readings of one table with one definition: an ALTER that changes a
// column's type changes the stored bytes, so the same rows hash differently.
// Kind "keys" is the row count plus a hash of the primary key columns, which
// survives a type change and is what a copy has to reproduce.
type TableSum struct {
	Rows     int64  `json:"rows"`
	Checksum string `json:"checksum"`
	Kind     string `json:"kind"`
	Error    string `json:"error,omitempty"`
}

func (s TableSum) Equal(other TableSum) bool {
	return s.Error == "" && other.Error == "" && s.Kind == other.Kind &&
		s.Rows == other.Rows && s.Checksum == other.Checksum
}

// ReadKeySum counts one table and hashes its primary key columns. A table
// without a primary key falls back to the row count alone, which the kind says.
func ReadKeySum(ctx context.Context, src Source, database, table string) TableSum {
	if !plainIdentifier(database) || !plainIdentifier(table) {
		return TableSum{Kind: "keys", Error: "table name must be a plain identifier"}
	}
	target := "`" + database + "`.`" + table + "`"
	columns, err := primaryKeyColumns(ctx, src, database, table)
	if err != nil {
		return TableSum{Kind: "keys", Error: redact(err.Error(), src.Password)}
	}
	if len(columns) == 0 {
		sum := ReadTableSum(ctx, src, database, table)
		sum.Kind = "rows"
		return sum
	}
	var parts []string
	for _, column := range columns {
		parts = append(parts, "`"+column+"`")
	}
	query := fmt.Sprintf("SELECT COUNT(*), IFNULL(SUM(CRC32(CONCAT_WS('#', %s))), 0) FROM %s",
		strings.Join(parts, ", "), target)
	out, err := queryMySQLText(ctx, src, query)
	if err != nil {
		return TableSum{Kind: "keys", Error: redact(err.Error(), src.Password)}
	}
	fields := strings.Split(strings.TrimSpace(lastLine(out)), "\t")
	if len(fields) < 2 {
		return TableSum{Kind: "keys", Error: "the key checksum did not parse: " + strings.TrimSpace(out)}
	}
	rows, parseErr := strconv.ParseInt(strings.TrimSpace(fields[0]), 10, 64)
	if parseErr != nil {
		return TableSum{Kind: "keys", Error: "the row count did not parse: " + fields[0]}
	}
	return TableSum{Kind: "keys", Rows: rows, Checksum: strings.TrimSpace(fields[1])}
}

func primaryKeyColumns(ctx context.Context, src Source, database, table string) ([]string, error) {
	out, err := queryMySQLText(ctx, src, fmt.Sprintf(
		`SELECT column_name FROM information_schema.key_column_usage
		  WHERE table_schema = %s AND table_name = %s AND constraint_name = 'PRIMARY'
		  ORDER BY ordinal_position`, quoteLiteral(database), quoteLiteral(table)))
	if err != nil {
		return nil, err
	}
	var columns []string
	for _, line := range strings.Split(out, "\n") {
		name := strings.TrimSpace(line)
		if !plainIdentifier(name) {
			continue
		}
		columns = append(columns, name)
	}
	return columns, nil
}

// ReadTableSum counts and checksums one table. MySQL's CHECKSUM TABLE reads the
// rows, so this costs one scan of each table involved.
func ReadTableSum(ctx context.Context, src Source, database, table string) TableSum {
	if !plainIdentifier(database) || !plainIdentifier(table) {
		return TableSum{Error: "table name must be a plain identifier"}
	}
	target := "`" + database + "`.`" + table + "`"
	out, err := queryMySQLText(ctx, src, "SELECT COUNT(*) FROM "+target)
	if err != nil {
		return TableSum{Error: redact(err.Error(), src.Password)}
	}
	rows, parseErr := strconv.ParseInt(strings.TrimSpace(lastLine(out)), 10, 64)
	if parseErr != nil {
		return TableSum{Error: "the row count did not parse: " + strings.TrimSpace(out)}
	}
	sums, err := queryMySQLText(ctx, src, "CHECKSUM TABLE "+target)
	if err != nil {
		return TableSum{Rows: rows, Kind: "table", Error: redact(err.Error(), src.Password)}
	}
	fields := strings.Split(strings.TrimSpace(lastLine(sums)), "\t")
	if len(fields) < 2 {
		return TableSum{Rows: rows, Kind: "table", Error: "the checksum did not parse: " + strings.TrimSpace(sums)}
	}
	return TableSum{Rows: rows, Checksum: strings.TrimSpace(fields[len(fields)-1]), Kind: "table"}
}

// TableRowVersions reads how many INSTANT column versions one table carries.
// MySQL allows 64 before an ADD or DROP COLUMN has to rebuild the table.
func TableRowVersions(ctx context.Context, src Source, database, table string) (int64, error) {
	if !plainIdentifier(database) || !plainIdentifier(table) {
		return 0, fmt.Errorf("table name must be a plain identifier")
	}
	// INNODB_TABLES names a table as database/table, not database.table.
	out, err := queryMySQLText(ctx, src, fmt.Sprintf(
		"SELECT IFNULL(MAX(total_row_versions), 0) FROM information_schema.INNODB_TABLES WHERE name = %s",
		quoteLiteral(database+"/"+table)))
	if err != nil {
		return 0, fmt.Errorf("%s", redact(err.Error(), src.Password))
	}
	value := strings.TrimSpace(lastLine(out))
	if value == "" {
		return 0, nil
	}
	versions, parseErr := strconv.ParseInt(value, 10, 64)
	if parseErr != nil {
		return 0, fmt.Errorf("the row version count did not parse: %q", value)
	}
	return versions, nil
}

// TableExists reports whether one table exists in a database.
func TableExists(ctx context.Context, src Source, database, table string) (bool, error) {
	if !plainIdentifier(database) || !plainIdentifier(table) {
		return false, fmt.Errorf("table name must be a plain identifier")
	}
	out, err := queryMySQLText(ctx, src, fmt.Sprintf(
		"SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = %s AND table_name = %s",
		quoteLiteral(database), quoteLiteral(table)))
	if err != nil {
		return false, fmt.Errorf("%s", redact(err.Error(), src.Password))
	}
	return strings.TrimSpace(lastLine(out)) != "0", nil
}

func lastLine(text string) string {
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if line := strings.TrimSpace(lines[i]); line != "" {
			return line
		}
	}
	return ""
}

// quoteLiteral writes a MySQL string literal. The caller passes identifiers
// that were checked, but the quote still escapes, because a database name may
// hold characters a check would not catch.
func quoteLiteral(value string) string {
	value = strings.ReplaceAll(value, `\`, `\\`)
	value = strings.ReplaceAll(value, `'`, `''`)
	return "'" + value + "'"
}

func plainIdentifier(name string) bool {
	if name == "" || len(name) > 64 {
		return false
	}
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '$':
		default:
			return false
		}
	}
	return true
}
