package engine

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"dmsx/internal/scratch"
)

func TestMongoConfigKeepsThePasswordPrivate(t *testing.T) {
	scratch.Use(t.TempDir())
	src := Source{
		Engine: MongoDB, Host: "mongo.example", Port: 27017, User: "root",
		Password: "secret-pass", Database: "shop",
	}
	cfg, err := writeMongoConfig(src, false)
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.remove()
	path := filepath.Join(cfg.dir, "connection.yml")
	assertPrivateFile(t, path, cfg.dir, "secret-pass")
	if strings.Contains(cfg.arg(), "secret-pass") {
		t.Fatalf("the config argument leaks the password: %s", cfg.arg())
	}
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "mongodb://root:secret-pass@mongo.example:27017/shop") {
		t.Fatalf("the config file does not hold the connection: %s", body)
	}

	restoreCfg, err := writeMongoConfig(src, true)
	if err != nil {
		t.Fatal(err)
	}
	defer restoreCfg.remove()
	body, err = os.ReadFile(filepath.Join(restoreCfg.dir, "connection.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "/?authSource=shop") {
		t.Fatalf("the restore config does not name the auth database: %s", body)
	}
	if strings.Contains(string(body), "/shop") {
		t.Fatalf("the restore config should not carry a database path: %s", body)
	}
}

func TestMongoRestoreRenamesOnlyToAnotherDatabase(t *testing.T) {
	cfg := &mongoConfig{dir: "cfg"}
	same := strings.Join(mongoRestoreArgs(cfg, "shop", "shop"), " ")
	if strings.Contains(same, "--nsFrom") || strings.Contains(same, "--nsTo") {
		t.Fatalf("same database restore has a rename: %s", same)
	}
	other := strings.Join(mongoRestoreArgs(cfg, "shop", "shop_copy"), " ")
	if !strings.Contains(other, "--nsFrom=shop.*") || !strings.Contains(other, "--nsTo=shop_copy.*") {
		t.Fatalf("cross database restore is missing the rename: %s", other)
	}
}

func TestReadMongoArchiveSourceReadsThePrelude(t *testing.T) {
	header := bsonDocument(
		bsonInt32("concurrent_collections", 4),
		bsonString("version", "0.1"),
	)
	collection := bsonDocument(
		bsonString("db", "shop"),
		bsonString("collection", "orders"),
		bsonString("metadata", `{"collectionName":"orders"}`),
		bsonInt64("size", 12),
	)
	raw := append([]byte{0x6d, 0xe2, 0x99, 0x81}, header...)
	raw = append(raw, collection...)
	raw = append(raw, bsonDocument(bsonString("db", "shop"), bsonString("collection", "customers"))...)

	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	if _, err := writer.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	gz, source, prefix, err := readMongoArchiveSource(bytes.NewReader(compressed.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	if source != "shop" {
		t.Fatalf("source database %q", source)
	}
	rest, err := io.ReadAll(gz)
	if err != nil {
		t.Fatal(err)
	}
	if string(append(prefix, rest...)) != string(raw) {
		t.Fatal("the prefix and the rest do not rebuild the archive")
	}

	bad := append([]byte{0, 0, 0, 0}, header...)
	compressed.Reset()
	writer = gzip.NewWriter(&compressed)
	_, _ = writer.Write(bad)
	_ = writer.Close()
	if _, _, _, err := readMongoArchiveSource(bytes.NewReader(compressed.Bytes())); err == nil {
		t.Fatal("a non-mongodump stream was accepted")
	}
}

func bsonDocument(elements ...[]byte) []byte {
	body := bytes.Join(elements, nil)
	size := 4 + len(body) + 1
	document := make([]byte, 4, size)
	binary.LittleEndian.PutUint32(document, uint32(size))
	document = append(document, body...)
	return append(document, 0)
}

func bsonElement(kind byte, name string, value []byte) []byte {
	element := []byte{kind}
	element = append(element, name...)
	element = append(element, 0)
	return append(element, value...)
}

func bsonString(name, value string) []byte {
	encoded := make([]byte, 4, 4+len(value)+1)
	binary.LittleEndian.PutUint32(encoded, uint32(len(value)+1))
	encoded = append(encoded, value...)
	encoded = append(encoded, 0)
	return bsonElement(0x02, name, encoded)
}

func bsonInt32(name string, value int32) []byte {
	encoded := make([]byte, 4)
	binary.LittleEndian.PutUint32(encoded, uint32(value))
	return bsonElement(0x10, name, encoded)
}

func bsonInt64(name string, value int64) []byte {
	encoded := make([]byte, 8)
	binary.LittleEndian.PutUint64(encoded, uint64(value))
	return bsonElement(0x12, name, encoded)
}
