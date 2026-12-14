package archive

import (
	"bytes"
	"context"
	"crypto/md5"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"
)

func TestPrefixedKeyMatchesColdQuery(t *testing.T) {
	if got := PrefixedKey("tenant/a", "dms_archives/shop/orders/2024_archive.parquet"); got != "tenant/a/dms_archives/shop/orders/2024_archive.parquet" {
		t.Fatal(got)
	}
	if got := PrefixedKey("", "dms_archives/shop/orders/2024_archive.parquet"); got != "dms_archives/shop/orders/2024_archive.parquet" {
		t.Fatal(got)
	}
}

func TestObjectKey(t *testing.T) {
	key, err := ObjectKey("shop", "orders", 2024, "")
	if err != nil {
		t.Fatal(err)
	}
	if key != "dms_archives/shop/orders/2024_archive.parquet" {
		t.Fatal(key)
	}
	if err := (Request{Database: "shop", Table: "orders", Year: 2024, Where: "create_time < '2025-01-01'"}).validate(); err != nil {
		t.Fatal(err)
	}
	manifest, err := ManifestKey("shop", "orders", 2024, "1700000000")
	if err != nil {
		t.Fatal(err)
	}
	if manifest != "dms_archives/shop/orders/2024_archive_1700000000.manifest.json" {
		t.Fatal(manifest)
	}
	// The manifest must never be picked up by the *.parquet glob a cold query
	// uses for the same table.
	if filepath.Ext(manifest) == ".parquet" {
		t.Fatal(manifest)
	}
}

type memTable struct {
	pk      PrimaryKey
	cols    []Column
	rows    [][]any
	deleted [][]any
}

func (m *memTable) PrimaryKey(context.Context) (PrimaryKey, error) { return m.pk, nil }
func (m *memTable) Columns(context.Context) ([]Column, error)      { return m.cols, nil }
func (m *memTable) Close()                                         {}

func (m *memTable) KeyStrings(row []any) []string {
	out := make([]string, len(m.pk))
	for i, name := range m.pk {
		for j, column := range m.cols {
			if column.Name == name && j < len(row) {
				out[i] = keyText(column.Kind, row[j])
			}
		}
	}
	return out
}

func (m *memTable) KeyValues(text []string) ([]any, error) {
	if len(text) != len(m.pk) {
		return nil, errors.New("key width")
	}
	out := make([]any, len(text))
	for i, name := range m.pk {
		kind := KindString
		for _, column := range m.cols {
			if column.Name == name {
				kind = column.Kind
			}
		}
		value, err := keyValue(kind, text[i])
		if err != nil {
			return nil, err
		}
		out[i] = value
	}
	return out, nil
}

func (m *memTable) FetchChunk(_ context.Context, after []any, limit int) ([][]any, error) {
	var out [][]any
	for _, row := range m.rows {
		if len(after) > 0 && !keyGreater(row[:len(m.pk)], after) {
			continue
		}
		if deleted(m.deleted, row[:len(m.pk)]) {
			continue
		}
		out = append(out, append([]any(nil), row...))
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (m *memTable) DeleteKeys(_ context.Context, keys [][]any) (int64, error) {
	var n int64
	for _, key := range keys {
		if deleted(m.deleted, key) {
			continue
		}
		m.deleted = append(m.deleted, append([]any(nil), key...))
		n++
	}
	return n, nil
}

func keyGreater(a, b []any) bool {
	for i := range a {
		ai, _ := a[i].(int64)
		bi, _ := b[i].(int64)
		if ai > bi {
			return true
		}
		if ai < bi {
			return false
		}
	}
	return false
}

func deleted(set [][]any, key []any) bool {
	for _, existing := range set {
		same := len(existing) == len(key)
		if same {
			for i := range key {
				if existing[i] != key[i] {
					same = false
					break
				}
			}
		}
		if same {
			return true
		}
	}
	return false
}

type memDest struct {
	mu   sync.Mutex
	objs map[string][]byte
}

func (m *memDest) Upload(_ context.Context, key string, body io.Reader) error {
	buf, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.objs == nil {
		m.objs = map[string][]byte{}
	}
	m.objs[key] = buf
	return nil
}

func (m *memDest) Open(_ context.Context, key string) (io.ReadCloser, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	body, ok := m.objs[key]
	if !ok {
		return nil, errors.New("missing")
	}
	return io.NopCloser(bytes.NewReader(body)), nil
}

func (m *memDest) Exists(_ context.Context, key string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.objs[key]
	return ok, nil
}

func TestArchiveChunksByPrimaryKeyAndDeletesNothing(t *testing.T) {
	table := &memTable{
		pk:   PrimaryKey{"id"},
		cols: []Column{{Name: "id", Kind: KindInt}, {Name: "note", Kind: KindString}},
		rows: [][]any{{int64(1), "a"}, {int64(2), "b"}, {int64(3), "c"}, {int64(4), "d"}, {int64(5), "e"}},
	}
	dest := &memDest{}
	var sealed []Batch
	result, err := Run(context.Background(), Request{
		Database: "shop", Table: "orders", Year: 2024, Where: "id > 0", BatchSize: 2, Stamp: "1700000000",
	}, table, dest, Hooks{OnBatch: func(batch Batch) error {
		sealed = append(sealed, batch)
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	if result.RowsArchived != 5 || len(result.Batches) != 3 || len(sealed) != 3 {
		t.Fatalf("%+v", result)
	}
	if len(table.deleted) != 0 {
		t.Fatalf("staging deleted rows: %v", table.deleted)
	}
	first := result.Batches[0]
	if len(first.First) != 1 || first.First[0] != "1" || first.Last[0] != "2" {
		t.Fatalf("batch range %+v", first)
	}
	if first.ObjectKey != "dms_archives/shop/orders/2024_archive_1700000000_1.parquet" {
		t.Fatal(first.ObjectKey)
	}
	sum := md5.Sum(dest.objs[first.ObjectKey])
	if first.MD5 != fmtHex(sum[:]) {
		t.Fatalf("md5 %s", first.MD5)
	}
}

func TestArchiveDoesNotSealWhenMD5Differs(t *testing.T) {
	table := &memTable{pk: PrimaryKey{"id"}, cols: []Column{{Name: "id", Kind: KindInt}}, rows: [][]any{{int64(1)}}}
	bad := &badDest{}
	sealed := 0
	_, err := Run(context.Background(), Request{Database: "shop", Table: "orders", Year: 2024, Where: "id < 10"}, table, bad, Hooks{OnBatch: func(Batch) error {
		sealed++
		return nil
	}})
	if err == nil || sealed != 0 || len(table.deleted) != 0 {
		t.Fatalf("err=%v sealed=%d deleted=%v", err, sealed, table.deleted)
	}
}

func TestArchiveCancelStopsBetweenBatches(t *testing.T) {
	table := &memTable{pk: PrimaryKey{"id"}, cols: []Column{{Name: "id", Kind: KindInt}}, rows: [][]any{{int64(1)}, {int64(2)}, {int64(3)}, {int64(4)}}}
	ctx, cancel := context.WithCancel(context.Background())
	count := 0
	_, err := Run(ctx, Request{Database: "shop", Table: "orders", Year: 2024, Where: "id > 0", BatchSize: 2}, table, &memDest{}, Hooks{OnProgress: func(p Progress) {
		if p.Phase == PhaseSealed {
			count++
			if count == 1 {
				cancel()
			}
		}
	}})
	if !errors.Is(err, context.Canceled) || count != 1 {
		t.Fatalf("err=%v sealed=%d", err, count)
	}
	if len(table.deleted) != 0 {
		t.Fatalf("staging deleted rows: %v", table.deleted)
	}
}

func TestArchiveResumesAfterTheSealedKey(t *testing.T) {
	rows := make([][]any, 6)
	for i := range rows {
		rows[i] = []any{int64(i + 1)}
	}
	table := &memTable{pk: PrimaryKey{"id"}, cols: []Column{{Name: "id", Kind: KindInt}}, rows: rows}
	dest := &memDest{}
	result, err := Run(context.Background(), Request{
		Database: "shop", Table: "orders", Year: 2024, Where: "id > 0", BatchSize: 2,
		Stamp: "1700000000", After: KeySet{"2"}, FirstBatch: 2,
	}, table, dest, Hooks{})
	if err != nil {
		t.Fatal(err)
	}
	if result.RowsArchived != 4 || len(result.Batches) != 2 {
		t.Fatalf("%+v", result)
	}
	// Batch numbers continue after the sealed ones, and the stamp does not
	// change, so a resumed batch cannot overwrite a checkpoint or an object.
	if result.Batches[0].Number != 3 || result.Batches[0].First[0] != "3" {
		t.Fatalf("%+v", result.Batches[0])
	}
	if result.Batches[0].ObjectKey != "dms_archives/shop/orders/2024_archive_1700000000_3.parquet" {
		t.Fatal(result.Batches[0].ObjectKey)
	}
}

func TestArchiveStopsOnSentinel(t *testing.T) {
	dir := t.TempDir()
	sentinel := filepath.Join(dir, "stop")
	if err := os.WriteFile(sentinel, []byte("stop\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	table := &memTable{pk: PrimaryKey{"id"}, cols: []Column{{Name: "id", Kind: KindInt}}, rows: [][]any{{int64(1)}}}
	result, err := Run(context.Background(), Request{
		Database: "shop", Table: "orders", Year: 2024, Where: "id > 0", Sentinel: sentinel,
	}, table, &memDest{}, Hooks{})
	if err != nil {
		t.Fatal(err)
	}
	if result.Stopped != "sentinel" || result.RowsArchived != 0 {
		t.Fatalf("%+v", result)
	}
}

func TestArchiveStopsOnRunTime(t *testing.T) {
	table := &memTable{pk: PrimaryKey{"id"}, cols: []Column{{Name: "id", Kind: KindInt}}, rows: [][]any{{int64(1)}}}
	result, err := Run(context.Background(), Request{
		Database: "shop", Table: "orders", Year: 2024, Where: "id > 0", RunTime: time.Nanosecond,
	}, table, &memDest{}, Hooks{})
	if err != nil {
		t.Fatal(err)
	}
	if result.Stopped != "run_time" {
		t.Fatalf("%+v", result)
	}
}

func TestArchiveWithNoMatchingRowSealsNothing(t *testing.T) {
	table := &memTable{pk: PrimaryKey{"id"}, cols: []Column{{Name: "id", Kind: KindInt}}}
	dest := &memDest{}
	sealed := 0
	result, err := Run(context.Background(), Request{
		Database: "shop", Table: "orders", Year: 2024, Where: "id > 0", BatchSize: 10,
	}, table, dest, Hooks{OnBatch: func(Batch) error {
		sealed++
		return nil
	}})
	if err != nil {
		t.Fatalf("a filter that matched no row failed the pass: %v", err)
	}
	if result.Stopped != "" || result.RowsArchived != 0 || len(result.Batches) != 0 || sealed != 0 {
		t.Fatalf("%+v", result)
	}
	if len(dest.objs) != 0 {
		t.Fatalf("an empty pass uploaded %d objects", len(dest.objs))
	}
}

func TestManifestCountsEveryBatch(t *testing.T) {
	batches := []Batch{
		{Number: 1, Rows: 2, ObjectKey: "a", MD5: "1"},
		{Number: 2, Rows: 3, ObjectKey: "b", MD5: "2"},
	}
	manifest := BuildManifest("job", "shop", "orders", "id > 0", 2024, "1700000000", true, batches, time.Now())
	if manifest.Rows != 5 || len(manifest.Batches) != 2 || !manifest.Complete {
		t.Fatalf("%+v", manifest)
	}
	body, err := manifest.JSON()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(body, []byte(`"firstKey"`)) || !bytes.Contains(body, []byte(`"rows": 5`)) {
		t.Fatalf("%s", body)
	}
}

type badDest struct{ memDest }

func (b *badDest) Open(ctx context.Context, key string) (io.ReadCloser, error) {
	rc, err := b.memDest.Open(ctx, key)
	if err != nil {
		return nil, err
	}
	body, _ := io.ReadAll(rc)
	rc.Close()
	if len(body) > 0 {
		body[0] ^= 0xff
	}
	return io.NopCloser(bytes.NewReader(body)), nil
}

func fmtHex(b []byte) string {
	const hexdigits = "0123456789abcdef"
	out := make([]byte, len(b)*2)
	for i, c := range b {
		out[i*2] = hexdigits[c>>4]
		out[i*2+1] = hexdigits[c&0x0f]
	}
	return string(out)
}

// writeObject writes one real parquet object into a local directory, so the
// purge test reads back bytes DuckDB wrote, not a stub.
func writeObject(t *testing.T, dir, key string, columns []Column, rows [][]any) {
	t.Helper()
	path := filepath.Join(dir, filepath.FromSlash(key))
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	i := 0
	if _, err := WriteParquet(file, columns, func() ([]any, error) {
		if i >= len(rows) {
			return nil, io.EOF
		}
		row := rows[i]
		i++
		return row, nil
	}); err != nil {
		file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestPurgeDeletesExactlyTheArchivedKeys(t *testing.T) {
	dir := t.TempDir()
	columns := []Column{{Name: "id", Kind: KindInt}, {Name: "note", Kind: KindString}}
	rows := [][]any{{int64(1), "a"}, {int64(2), "b"}, {int64(3), "c"}}
	key := "dms_archives/shop/orders/2024_archive_1_1.parquet"
	writeObject(t, dir, key, columns, rows)

	reader, err := OpenReader(context.Background(), Source{LocalDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	// The primary table still holds the rows plus one that never matched.
	table := &memTable{
		pk:   PrimaryKey{"id"},
		cols: columns,
		rows: [][]any{{int64(1), "a"}, {int64(2), "b"}, {int64(3), "c"}, {int64(9), "keep"}},
	}
	out, err := PurgeBatch(context.Background(), table, reader, Batch{Number: 1, ObjectKey: key, Rows: 3}, 1)
	if err != nil {
		t.Fatal(err)
	}
	if out.Rows != 3 || out.Deleted != 3 {
		t.Fatalf("%+v", out)
	}
	if len(table.deleted) != 3 {
		t.Fatalf("deleted %v", table.deleted)
	}
	if deleted(table.deleted, []any{int64(9)}) {
		t.Fatal("purge deleted a row that was not archived")
	}
}

func TestPurgeRefusesAnObjectShorterThanItsCheckpoint(t *testing.T) {
	dir := t.TempDir()
	columns := []Column{{Name: "id", Kind: KindInt}}
	key := "dms_archives/shop/orders/2024_archive_1_1.parquet"
	writeObject(t, dir, key, columns, [][]any{{int64(1)}, {int64(2)}})
	reader, err := OpenReader(context.Background(), Source{LocalDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	table := &memTable{pk: PrimaryKey{"id"}, cols: columns}
	out, err := PurgeBatch(context.Background(), table, reader, Batch{Number: 1, ObjectKey: key, Rows: 10}, 1)
	if err == nil {
		t.Fatal("expected a short object to be reported")
	}
	if out.Rows != 2 || out.Deleted != 2 {
		t.Fatalf("%+v", out)
	}
}

func TestRestoreValueWritesTheColumnType(t *testing.T) {
	if got := restoreValue("DATETIME", "2024-03-01T00:00:00Z"); got != "2024-03-01 00:00:00" {
		t.Fatalf("%v", got)
	}
	if got := restoreValue("DATETIME", "2024-03-01T05:06:07.5Z"); got != "2024-03-01 05:06:07.5" {
		t.Fatalf("%v", got)
	}
	if got := restoreValue("DATE", "2024-03-01T00:00:00Z"); got != "2024-03-01" {
		t.Fatalf("%v", got)
	}
	if got := restoreValue("BIGINT", int64(7)); got != int64(7) {
		t.Fatalf("%v", got)
	}
	if got := restoreValue("VARCHAR", []byte("x")); got != "x" {
		t.Fatalf("%v", got)
	}
}

func TestKeyTextRoundTrips(t *testing.T) {
	for _, kind := range []Kind{KindInt, KindDouble, KindBool, KindString} {
		var value any
		switch kind {
		case KindInt:
			value = int64(42)
		case KindDouble:
			value = 1.5
		case KindBool:
			value = true
		default:
			value = "abc"
		}
		text := keyText(kind, value)
		back, err := keyValue(kind, text)
		if err != nil {
			t.Fatalf("%v: %v", kind, err)
		}
		if got := keyText(kind, back); got != text {
			t.Fatalf("%v: %q != %q", kind, got, text)
		}
	}
	if got, _ := keyValue(KindInt, "18446744073709551615"); strconv.FormatInt(got.(int64), 10) != "" {
		// Overflow is an error, not a silent zero.
		if got.(int64) == 0 {
			t.Fatal("overflow became zero")
		}
	}
}
