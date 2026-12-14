//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"dmsx/internal/engine"
)

// One live MySQL 8.4 and one live MariaDB 11.4. They are different servers:
// a dump and a restore have to work against both.
type logicalServer struct {
	service    string
	port       int
	portEnv    string
	engineName string
	collation  string
	client     string
}

var (
	mysqlServer   = logicalServer{service: "mysql", port: 13306, portEnv: "DMSX_E2E_MYSQL_PORT", engineName: engine.MySQL, collation: "utf8mb4_0900_ai_ci", client: "mysql"}
	mariadbServer = logicalServer{service: "mariadb", port: 13307, portEnv: "DMSX_E2E_MARIADB_PORT", engineName: engine.MariaDB, collation: "utf8mb4_general_ci", client: "mariadb"}
)

// hostPort is the port the compose file published, which the environment may
// have moved so two suites can run side by side.
func (s logicalServer) hostPort() int {
	if value := os.Getenv(s.portEnv); value != "" {
		if port, err := strconv.Atoi(value); err == nil {
			return port
		}
	}
	return s.port
}

func (s logicalServer) password() string { return "dmsx-e2e" }

// script runs a client script inside the container. The client is what
// understands DELIMITER, so a routine body arrives whole.
func (s logicalServer) script(t *testing.T, body string) {
	t.Helper()
	cmd := exec.Command("docker", e2eCompose("exec", "-T", s.service,
		s.client, "-uroot", "-p"+s.password(), "--default-character-set=utf8mb4")...)
	cmd.Stdin = strings.NewReader(body)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s script: %v\n%s", s.service, err, out)
	}
}

func (s logicalServer) scalar(t *testing.T, query string) string {
	t.Helper()
	cmd := exec.Command("docker", e2eCompose("exec", "-T", s.service,
		s.client, "-uroot", "-p"+s.password(), "--default-character-set=utf8mb4", "-N", "-B", "-e", query)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("%s: %v\n%s", query, err, stderr.String())
	}
	return lastLine(out)
}

func (s logicalServer) source(database string) engine.Source {
	return engine.Source{
		Engine:   s.engineName,
		Host:     "127.0.0.1",
		Port:     s.hostPort(),
		User:     "root",
		Password: s.password(),
		Database: database,
		Version:  "8.4",
		// The fixture has a trigger and an event, and a plan asks for them
		// with these two switches.
		IncludeTriggers: true,
		IncludeEvents:   true,
	}
}

// matrixScript is the fixture: every column type a logical dump has to carry,
// the table shapes that break a naive dump, and the objects that have to be
// created after the data.
func matrixScript(database, collation string) string {
	return fmt.Sprintf(`
SET NAMES utf8mb4;
DROP DATABASE IF EXISTS %[1]s;
CREATE DATABASE %[1]s CHARACTER SET utf8mb4 COLLATE %[2]s;
USE %[1]s;

CREATE TABLE t_types (
  id INT NOT NULL AUTO_INCREMENT PRIMARY KEY,
  c_tiny TINYINT, c_small SMALLINT, c_medium MEDIUMINT, c_big BIGINT,
  c_ubig BIGINT UNSIGNED,
  c_dec DECIMAL(30,10), c_float FLOAT, c_double DOUBLE,
  c_bit BIT(12),
  c_char CHAR(8), c_varchar VARCHAR(191), c_text TEXT, c_longtext LONGTEXT,
  c_bin BINARY(4), c_varbin VARBINARY(16), c_blob BLOB, c_longblob LONGBLOB,
  c_date DATE, c_time TIME(6), c_datetime DATETIME(6), c_timestamp TIMESTAMP(6) NULL, c_year YEAR,
  c_enum ENUM('a','b','c''d'), c_set SET('x','y'),
  c_json JSON,
  c_point POINT,
  c_stored INT AS (c_small * 2) STORED,
  c_virtual VARCHAR(16) AS (CONCAT(c_char, '!')) VIRTUAL
) ENGINE=InnoDB;

INSERT INTO t_types (c_tiny,c_small,c_medium,c_big,c_ubig,c_dec,c_float,c_double,c_bit,
  c_char,c_varchar,c_text,c_longtext,c_bin,c_varbin,c_blob,c_longblob,
  c_date,c_time,c_datetime,c_timestamp,c_year,c_enum,c_set,c_json,c_point)
VALUES
(1,2,3,-4,18446744073709551615,'1234567890123456789.0123456789',1.5,2.718281828459045,b'101010101010',
 'emoji😀','quote''semi;colon','text;with;semicolons','long 😀 text',0x01020304,0x00FF10,X'000102',X'00FF0000',
 '2024-02-29','23:59:59.999999','2024-02-29 23:59:59.999999','2024-02-29 23:59:59.999999',2024,'c''d','x,y',
 '{"a": 1, "b": [1,2,{"c":"😀"}], "n": null}',ST_GeomFromText('POINT(1 2)')),
(NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,
 NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL),
(0,0,0,0,0,'-0.0000000001',-1.5,-1e-300,b'000000000000',
 '','','','',X'00',X'00',X'F0',X'F0',
 '1000-01-01','-838:59:59.000000','1000-01-01 00:00:00.000000',NULL,1901,'a','', 'null',ST_GeomFromText('POINT(-1.5 -2.5)')),
(-128,32767,8388607,9223372036854775807,0,'-9999999999999999999.9999999999',0,0,b'111111111111',
 'eightchr','a\0b','\ttab\r\n','x',X'FFFFFFFF',X'FFFF',X'00',X'00',
 '9999-12-31','838:59:58.999999','9999-12-31 23:59:59.999999','2038-01-19 03:14:07.999999',2155,'b','x,y','[1,2,3]',ST_GeomFromText('POINT(0 0)'));

CREATE TABLE t_parts (
  id INT NOT NULL, created DATE NOT NULL, note VARCHAR(32),
  PRIMARY KEY (id, created)
) ENGINE=InnoDB
PARTITION BY RANGE (YEAR(created)) (
  PARTITION p2023 VALUES LESS THAN (2024),
  PARTITION p2024 VALUES LESS THAN (2025),
  PARTITION pmax VALUES LESS THAN MAXVALUE
);
INSERT INTO t_parts VALUES (1,'2023-05-01','old'),(2,'2024-05-01','new'),(3,'2030-01-01','future');

CREATE TABLE t_nopk (a INT, b VARCHAR(8)) ENGINE=InnoDB;
INSERT INTO t_nopk VALUES (1,'x'),(1,'x'),(2,NULL);

CREATE TABLE t_empty (id INT PRIMARY KEY) ENGINE=InnoDB;

CREATE TABLE t_latin1 (id INT PRIMARY KEY, v VARCHAR(16)) ENGINE=InnoDB DEFAULT CHARSET=latin1;
INSERT INTO t_latin1 VALUES (1, CONVERT(0xE9E8E7 USING latin1));

CREATE TABLE t_myisam (id INT PRIMARY KEY, v VARCHAR(8)) ENGINE=MyISAM;
INSERT INTO t_myisam VALUES (1,'a');

CREATE VIEW v_types AS SELECT id, c_varchar FROM t_types WHERE id < 3;

DELIMITER //
CREATE PROCEDURE p_count(OUT total INT)
BEGIN
  SELECT COUNT(*) INTO total FROM t_types;
  SELECT total;
END//
CREATE FUNCTION f_double(x INT) RETURNS INT DETERMINISTIC
BEGIN
  RETURN x * 2;
END//
DELIMITER ;

-- The trigger is created after the rows above, so a restore that puts
-- triggers back before the data marks the restored rows differently.
CREATE TRIGGER trg_parts BEFORE INSERT ON t_parts FOR EACH ROW SET NEW.note = CONCAT(NEW.note, '!');

CREATE EVENT e_cleanup ON SCHEDULE EVERY 1 DAY DO DELETE FROM t_empty WHERE id < 0;
`, database, collation)
}

// TestNativeLogicalRoundTrip dumps a database with dmsx's own writer and
// restores it into another name on the same server, then reads the values and
// the objects back.
func TestNativeLogicalRoundTrip(t *testing.T) {
	if err := compose("up", "-d", "--wait"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = compose("down", "-v") })
	for _, server := range []logicalServer{mysqlServer, mariadbServer} {
		server := server
		t.Run(server.engineName, func(t *testing.T) {
			t.Parallel()
			testRoundTrip(t, server)
		})
	}
}

func testRoundTrip(t *testing.T, server logicalServer) {
	source, restored := "matrix", "matrix_copy"
	server.script(t, matrixScript(source, server.collation))
	server.script(t, "DROP DATABASE IF EXISTS "+restored+";")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	src := server.source(source)
	var body bytes.Buffer
	format, err := engine.Dump(ctx, src, &body)
	if err != nil {
		t.Fatalf("dump: %v", err)
	}
	if format.Name != "mysql-native" && format.Name != "mariadb-native" {
		t.Fatalf("dump format %q", format.Name)
	}
	if body.Len() < 1000 {
		t.Fatalf("dump is %d bytes", body.Len())
	}
	stream := body.String()
	for _, wanted := range []string{"-- dmsx:format", "-- dmsx:snapshot", "-- dmsx:database", "-- dmsx:table", "DELIMITER ;;", "CREATE TABLE `t_parts`", "PARTITION BY RANGE"} {
		if !strings.Contains(stream, wanted) {
			t.Fatalf("the dump does not hold %q", wanted)
		}
	}
	if strings.Contains(stream, "DEFINER=") {
		t.Fatal("the dump carries a DEFINER, which needs the source login on the target")
	}
	// A plan that does not want the triggers and the events of a table gets
	// neither.
	without := src
	without.IncludeTriggers = false
	without.IncludeEvents = false
	var bare bytes.Buffer
	if _, err := engine.Dump(ctx, without, &bare); err != nil {
		t.Fatalf("dump without triggers: %v", err)
	}
	if strings.Contains(bare.String(), "CREATE TRIGGER") || strings.Contains(bare.String(), "CREATE EVENT") {
		t.Fatal("a dump that was told to leave triggers and events out carried them")
	}
	t.Logf("%s dump: %d bytes, %d statements", server.engineName, body.Len(), strings.Count(stream, ";\n"))

	target := server.source(restored)
	target.Verify = true
	_, report, err := engine.Restore(ctx, target, format, bytesOpen(body.Bytes()))
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	if report.Digest != "ok" {
		t.Fatalf("restore report %+v", report)
	}
	t.Logf("%s restore: %+v", server.engineName, report)

	for _, query := range []string{
		"SELECT COUNT(*) FROM %s.t_types",
		"SELECT HEX(c_blob) FROM %s.t_types WHERE id = 1",
		"SELECT HEX(c_bit) FROM %s.t_types WHERE id = 1",
		"SELECT c_dec FROM %s.t_types WHERE id = 1",
		"SELECT c_ubig FROM %s.t_types WHERE id = 1",
		"SELECT c_varchar FROM %s.t_types WHERE id = 1",
		"SELECT c_longtext FROM %s.t_types WHERE id = 1",
		"SELECT c_enum FROM %s.t_types WHERE id = 1",
		"SELECT HEX(c_point) FROM %s.t_types WHERE id = 1",
		"SELECT CAST(c_json AS CHAR) FROM %s.t_types WHERE id = 1",
		"SELECT c_timestamp FROM %s.t_types WHERE id = 1",
		"SELECT c_time FROM %s.t_types WHERE id = 3",
		"SELECT HEX(v) FROM %s.t_latin1",
		"SELECT COUNT(*) FROM %s.t_nopk",
		"SELECT COUNT(*) FROM %s.t_empty",
		"SELECT SUM(c_stored) FROM %s.t_types",
		"SELECT COUNT(*) FROM %s.t_myisam",
		"SELECT GROUP_CONCAT(note ORDER BY id) FROM %s.t_parts",
	} {
		assertSameScalar(t, server, source, restored, query)
	}
	// A generated column is not in the INSERT, so a wrong column list would
	// fail here rather than pass silently.
	if value := server.scalar(t, "SELECT c_virtual FROM "+restored+".t_types WHERE id = 1"); value != "emoji😀!" {
		t.Fatalf("generated column %q", value)
	}
	// The partition layout is part of the CREATE statement.
	if parts := server.scalar(t, "SELECT COUNT(*) FROM information_schema.partitions WHERE table_schema = '"+restored+"' AND table_name = 't_parts'"); parts != "3" {
		t.Fatalf("the restored table has %s partitions", parts)
	}
	for _, object := range []struct{ schema, name, kind string }{
		{"information_schema.views", "v_types", "view"},
		{"information_schema.routines", "p_count", "procedure"},
		{"information_schema.routines", "f_double", "function"},
		{"information_schema.triggers", "trg_parts", "trigger"},
		{"information_schema.events", "e_cleanup", "event"},
	} {
		column := "table_name"
		switch object.kind {
		case "procedure", "function":
			column = "routine_name"
		case "trigger":
			column = "trigger_name"
		case "event":
			column = "event_name"
		}
		schema := "table_schema"
		if object.kind == "procedure" || object.kind == "function" {
			schema = "routine_schema"
		}
		if object.kind == "trigger" {
			schema = "trigger_schema"
		}
		if object.kind == "event" {
			schema = "event_schema"
		}
		query := fmt.Sprintf("SELECT COUNT(*) FROM %s WHERE %s = '%s' AND %s = '%s'", object.schema, schema, restored, column, object.name)
		if count := server.scalar(t, query); count != "1" {
			t.Fatalf("the restored database holds %s %s: %s", count, object.kind, object.name)
		}
	}
	// A view stores the database it was written with, so a copy has to be
	// rewritten to name the copy.
	view := server.scalar(t, "SELECT VIEW_DEFINITION FROM information_schema.views WHERE table_schema = '"+restored+"' AND table_name = 'v_types'")
	if !strings.Contains(view, "`"+restored+"`") {
		t.Fatalf("the restored view names %s", view)
	}
	// A restore run a second time lands on the same database: the view of the
	// first run is still there, so the run has to replace it rather than stop
	// on it or clear a table that shares its name.
	_, second, err := engine.Restore(ctx, target, format, bytesOpen(body.Bytes()))
	if err != nil {
		t.Fatalf("second restore: %v", err)
	}
	if second.Digest != "ok" {
		t.Fatalf("second restore report %+v", second)
	}
	assertSameScalar(t, server, source, restored, "SELECT COUNT(*) FROM %s.t_types")
	assertSameScalar(t, server, source, restored, "SELECT GROUP_CONCAT(note ORDER BY id) FROM %s.t_parts")
	// The trigger was created after the rows; if it had been created before
	// them the restored rows would carry the mark.
	if marked := server.scalar(t, "SELECT COUNT(*) FROM "+restored+".t_parts WHERE note LIKE '%!'"); marked != "0" {
		t.Fatalf("%s restored rows were marked by the trigger", marked)
	}
	server.script(t, "INSERT INTO "+restored+".t_parts VALUES (4,'2024-06-01','fresh');")
	if note := server.scalar(t, "SELECT note FROM "+restored+".t_parts WHERE id = 4"); note != "fresh!" {
		t.Fatalf("the restored trigger did not fire: %q", note)
	}
}

// assertSameScalar compares one value between the source and the copy. The
// query names the database with %s.
func assertSameScalar(t *testing.T, server logicalServer, source, restored, query string) {
	t.Helper()
	inSource := server.scalar(t, fmt.Sprintf(query, source))
	inRestore := server.scalar(t, fmt.Sprintf(query, restored))
	if inSource != inRestore {
		t.Fatalf("%s\n source %q, restored %q", query, inSource, inRestore)
	}
}

// TestNativeSnapshotIsOneInstant proves the claim the manifest makes: writes
// that land after the snapshot but before the rows are read are invisible to
// every database of the run.
func TestNativeSnapshotIsOneInstant(t *testing.T) {
	if err := compose("up", "-d", "--wait"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = compose("down", "-v") })
	for _, server := range []logicalServer{mysqlServer, mariadbServer} {
		server := server
		t.Run(server.engineName, func(t *testing.T) {
			t.Parallel()
			testOneInstant(t, server)
		})
	}
}

func testOneInstant(t *testing.T, server logicalServer) {
	first, second := "instant_one", "instant_two"
	setup := "DROP DATABASE IF EXISTS %s; CREATE DATABASE %s; CREATE TABLE %s.t (id INT PRIMARY KEY, tag VARCHAR(32)); INSERT INTO %s.t VALUES (1,'a'),(2,'b'),(3,'c');"
	server.script(t, fmt.Sprintf(setup, first, first, first, first))
	server.script(t, fmt.Sprintf(setup, second, second, second, second))

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	src := server.source("")
	before := engine.ReadSnapshotPosition(ctx, src)
	snapshot, err := engine.OpenMySQLSnapshot(ctx, src, []string{first, second}, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer snapshot.Close()
	info := snapshot.Info()
	if !info.Consistent || info.Lock != "flush-tables-with-read-lock" {
		t.Fatalf("the snapshot is %+v", info)
	}
	if info.Position.File == "" || info.Position.Offset == 0 {
		t.Fatalf("the snapshot has no position: %+v", info.Position)
	}
	if server.engineName == engine.MySQL && info.Position.GTID == "" {
		t.Fatalf("the snapshot has no GTID set: %+v", info.Position)
	}
	if info.Position.File != before.File || info.Position.Offset < before.Offset {
		t.Fatalf("the recorded position %s:%d is behind %s:%d", info.Position.File, info.Position.Offset, before.File, before.Offset)
	}

	// These writes land after the read view and before any row is read.
	server.script(t, "INSERT INTO "+first+".t VALUES (9,'after-the-snapshot'); INSERT INTO "+second+".t VALUES (9,'after-the-snapshot');")

	for _, database := range []string{first, second} {
		one := src
		one.Database = database
		one.Snapshot = snapshot
		var body bytes.Buffer
		if _, err := engine.Dump(ctx, one, &body); err != nil {
			t.Fatalf("%s: %v", database, err)
		}
		stream := body.String()
		if strings.Contains(stream, "after-the-snapshot") {
			t.Fatalf("%s holds a row written after the snapshot", database)
		}
		if !strings.Contains(stream, `"consistent":true`) {
			t.Fatalf("%s does not record one instant: %s", database, firstLine(stream))
		}
		if !strings.Contains(stream, info.Position.File) {
			t.Fatalf("%s does not record the position %s", database, info.Position.File)
		}
	}
	if after := engine.ReadSnapshotPosition(ctx, src); after.Offset <= info.Position.Offset {
		t.Fatalf("the position did not move: %+v", after)
	}
	t.Logf("%s one instant at %s:%d gtid=%s lock=%s", server.engineName,
		info.Position.File, info.Position.Offset, info.Position.GTID, info.Lock)
}

// TestNativeDumpStreams stops the reader in the middle of a dump. A dump that
// had staged the database locally would report success; this one has to report
// the write error.
func TestNativeDumpStreams(t *testing.T) {
	if err := compose("up", "-d", "--wait"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = compose("down", "-v") })
	server := mysqlServer
	server.script(t, `
DROP DATABASE IF EXISTS streamed;
CREATE DATABASE streamed;
CREATE TABLE streamed.t (id INT NOT NULL PRIMARY KEY, body VARCHAR(200) NOT NULL);
SET SESSION cte_max_recursion_depth = 200000;
INSERT INTO streamed.t (id, body)
  WITH RECURSIVE seq (n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < 100000)
  SELECT n, REPEAT('x', 100) FROM seq;
`)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	src := server.source("streamed")
	writer := &cappedWriter{left: 256 << 10}
	_, err := engine.Dump(ctx, src, writer)
	if err == nil {
		t.Fatal("a dump whose reader stopped reported success")
	}
	if writer.written < 256<<10 {
		t.Fatalf("only %d bytes reached the reader", writer.written)
	}
	if !strings.Contains(err.Error(), "capped") {
		t.Fatalf("the write error was lost: %v", err)
	}

	// The same database through a reader that takes everything must restore.
	var body bytes.Buffer
	format, err := engine.Dump(ctx, src, &body)
	if err != nil {
		t.Fatal(err)
	}
	server.script(t, "DROP DATABASE IF EXISTS streamed_copy;")
	target := server.source("streamed_copy")
	target.Verify = true
	_, report, err := engine.Restore(ctx, target, format, bytesOpen(body.Bytes()))
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	if report.Rows != 100000 || report.Digest != "ok" {
		t.Fatalf("report %+v", report)
	}
	t.Logf("100000 rows: dump %d bytes, restore %+v", body.Len(), report)
}

type cappedWriter struct {
	left    int
	written int
}

func (w *cappedWriter) Write(p []byte) (int, error) {
	if len(p) > w.left {
		n := w.left
		w.written += n
		w.left = 0
		return n, errors.New("the reader stopped taking bytes (capped)")
	}
	w.left -= len(p)
	w.written += len(p)
	return len(p), nil
}

// TestClientDumpModeStillWorks keeps the mode dmsx had before it wrote its own
// dump: the client tools produce the stream and the client runs it back.
func TestClientDumpModeStillWorks(t *testing.T) {
	for _, binary := range []string{"mysqldump", "mysql"} {
		if _, err := exec.LookPath(binary); err != nil {
			t.Skipf("%s is not installed, so the client mode cannot be checked here", binary)
		}
	}
	if err := compose("up", "-d", "--wait"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = compose("down", "-v") })
	server := mysqlServer
	server.script(t, matrixScript("client_mode", server.collation))
	server.script(t, "DROP DATABASE IF EXISTS client_mode_copy;")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	src := server.source("client_mode")
	src.DumpMode = engine.DumpClient
	var body bytes.Buffer
	format, err := engine.Dump(ctx, src, &body)
	if err != nil {
		t.Fatalf("client dump: %v", err)
	}
	if format.Name != "mysql-sql" {
		t.Fatalf("client dump format %q", format.Name)
	}
	if !strings.Contains(body.String(), "CREATE TABLE") {
		t.Fatalf("client dump is %d bytes", body.Len())
	}
	if _, _, err := engine.Restore(ctx, server.source("client_mode_copy"), format, bytesOpen(body.Bytes())); err != nil {
		t.Fatalf("client restore: %v", err)
	}
	if rows := server.scalar(t, "SELECT COUNT(*) FROM client_mode_copy.t_types"); rows != "4" {
		t.Fatalf("the client restore holds %s rows", rows)
	}
	t.Logf("client mode: dump %d bytes, restore rows=4", body.Len())
}

// bytesOpen hands engine.Restore the same bytes on every pass, so a native
// restore reads the script from memory like any other stored object.
func bytesOpen(body []byte) engine.OpenStream {
	return func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(body)), nil
	}
}
