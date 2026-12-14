package engine

import (
	"strings"
	"testing"
)

func literal(t *testing.T, dataType, columnType string, value []byte) string {
	t.Helper()
	return string(appendMySQLLiteral(nil, mysqlColumn{DataType: dataType, ColumnType: columnType}, value))
}

func TestMySQLLiteralsFollowTheColumnType(t *testing.T) {
	cases := []struct {
		dataType, columnType string
		value                string
		want                 string
	}{
		// A number goes bare, so the value keeps its exact precision.
		{"decimal", "decimal(20,6)", "12345678901234.567890", "12345678901234.567890"},
		{"bigint", "bigint unsigned", "18446744073709551615", "18446744073709551615"},
		{"double", "double", "1.7976931348623157e308", "1.7976931348623157e308"},
		// A binary column is hex: a blob is bytes, not text.
		{"blob", "blob", "\x00\xff\x10", "X'00FF10'"},
		{"bit", "bit(10)", "\x02\xaa", "X'02AA'"},
		{"geometry", "geometry", "\x00\x00\x00\x00\x01\x01", "X'000000000101'"},
		// Text is quoted, and every byte that would end the literal early is
		// escaped.
		{"varchar", "varchar(32)", "it's", `'it\'s'`},
		{"text", "text", "a\\b", `'a\\b'`},
		{"json", "json", `{"a": "b"}`, `'{"a": "b"}'`},
		{"datetime", "datetime(6)", "2024-03-01 10:00:00.000001", "'2024-03-01 10:00:00.000001'"},
		{"time", "time(6)", "12:34:56.123456", "'12:34:56.123456'"},
		{"varchar", "varchar(8)", "line\nbreak", `'line\nbreak'`},
		{"varchar", "varchar(8)", "nul\x00byte", `'nul\0byte'`},
		{"varchar", "varchar(8)", "", "''"},
	}
	for _, one := range cases {
		if got := literal(t, one.dataType, one.columnType, []byte(one.value)); got != one.want {
			t.Fatalf("%s %q: %s, want %s", one.dataType, one.value, got, one.want)
		}
	}
	if got := literal(t, "int", "int", nil); got != "NULL" {
		t.Fatalf("NULL became %s", got)
	}
	// A number column that returns something that is not a number is quoted
	// instead of written bare, so a surprise cannot become SQL.
	if got := literal(t, "int", "int", []byte("1);DROP TABLE t;--")); !strings.HasPrefix(got, "'") {
		t.Fatalf("a non-number in a number column became %s", got)
	}
}

// The digest has to be the same whichever order the rows are read in, because
// two dumps of one table may interleave differently.
func TestRowDigestDoesNotDependOnRowOrder(t *testing.T) {
	rows := [][][]byte{
		{[]byte("1"), []byte("a")},
		{[]byte("2"), nil},
		{[]byte("3"), []byte("")},
	}
	forward := &rowDigest{}
	for _, row := range rows {
		forward.Add(row)
	}
	backward := &rowDigest{}
	for i := len(rows) - 1; i >= 0; i-- {
		backward.Add(rows[i])
	}
	if forward.Hex() != backward.Hex() || forward.rows != backward.rows {
		t.Fatalf("order changed the digest: %s/%d and %s/%d",
			forward.Hex(), forward.rows, backward.Hex(), backward.rows)
	}
	// NULL and the empty string are different values and have to differ.
	withNull := &rowDigest{}
	withNull.Add([][]byte{[]byte("1"), nil})
	withEmpty := &rowDigest{}
	withEmpty.Add([][]byte{[]byte("1"), []byte("")})
	if withNull.Hex() == withEmpty.Hex() {
		t.Fatal("NULL and the empty string hash the same")
	}
	// A repeated row is a different table, not the same one.
	once := &rowDigest{}
	once.Add(rows[0])
	twice := &rowDigest{}
	twice.Add(rows[0])
	twice.Add(rows[0])
	if once.Hex() == twice.Hex() {
		t.Fatal("a repeated row left the digest unchanged")
	}
}

func TestStripMySQLDefiner(t *testing.T) {
	cases := map[string]string{
		"CREATE ALGORITHM=UNDEFINED DEFINER=`root`@`localhost` SQL SECURITY DEFINER VIEW `v` AS select 1": "CREATE ALGORITHM=UNDEFINED SQL SECURITY DEFINER VIEW `v` AS select 1",
		"CREATE DEFINER=`root`@`%` TRIGGER `t` BEFORE INSERT ON `x` FOR EACH ROW SET NEW.a = 1":           "CREATE TRIGGER `t` BEFORE INSERT ON `x` FOR EACH ROW SET NEW.a = 1",
		"CREATE DEFINER='odd name'@'host' EVENT `e` ON SCHEDULE EVERY 1 DAY DO SELECT 1":                  "CREATE EVENT `e` ON SCHEDULE EVERY 1 DAY DO SELECT 1",
		"CREATE DEFINER=csv@localhost PROCEDURE `p`() SELECT 1":                                           "CREATE PROCEDURE `p`() SELECT 1",
		"CREATE TABLE `t` (`a` int)": "CREATE TABLE `t` (`a` int)",
	}
	for input, want := range cases {
		if got := stripMySQLDefiner(input); got != want {
			t.Fatalf("%s\n became %s\n want %s", input, got, want)
		}
	}
	// A definer named in the body is not the clause and stays.
	body := "CREATE PROCEDURE `p`() SELECT 'DEFINER=`root`@`localhost`'"
	if got := stripMySQLDefiner(body); got != body {
		t.Fatalf("body changed: %s", got)
	}
}

func TestParseDropTableStatement(t *testing.T) {
	name, ok := parseDropTableStatement("DROP TABLE IF EXISTS `we``ird`")
	if !ok || name != "we`ird" {
		t.Fatalf("%q %v", name, ok)
	}
	if _, ok := parseDropTableStatement("DROP VIEW IF EXISTS `v`"); ok {
		t.Fatal("a DROP VIEW was read as a DROP TABLE")
	}
}

func TestCreateObject(t *testing.T) {
	cases := map[string]struct{ kind, name string }{
		"CREATE TABLE `orders` (\n `id` int\n)":                                               {"table", "orders"},
		"CREATE TABLE IF NOT EXISTS `orders` (`id` int)":                                      {"table", "orders"},
		"create table `we``ird` (`id` int)":                                                   {"table", "we`ird"},
		"CREATE ALGORITHM=UNDEFINED SQL SECURITY DEFINER VIEW `v` AS select 1":                {"view", "v"},
		"CREATE ALGORITHM=UNDEFINED SQL SECURITY DEFINER VIEW `shop`.`v` AS select 1":         {"view", "v"},
		"CREATE PROCEDURE `p_count`() BEGIN SELECT COUNT(*) INTO @n FROM `t`; END":            {"procedure", "p_count"},
		"CREATE FUNCTION `f_double`(x INT) RETURNS int DETERMINISTIC BEGIN RETURN x * 2; END": {"function", "f_double"},
		"CREATE TRIGGER `trg` BEFORE INSERT ON `t` FOR EACH ROW SET @a = 1":                   {"trigger", "trg"},
		"CREATE EVENT `e` ON SCHEDULE EVERY 1 DAY DO DELETE FROM `t`":                         {"event", "e"},
	}
	for input, want := range cases {
		kind, name, ok := createObject(input)
		if !ok || kind != want.kind || name != want.name {
			t.Fatalf("%s\n gave %q %q %v, want %q %q", input, kind, name, ok, want.kind, want.name)
		}
	}
	if _, name, ok := createObject("SET SESSION sql_mode = 'x'"); ok {
		t.Fatalf("a session statement named %q", name)
	}
	if !isDropViewStatement("drop view if exists `v`") {
		t.Fatal("a DROP VIEW was not recognised")
	}
	if isDropViewStatement("DROP TABLE IF EXISTS `v`") {
		t.Fatal("a DROP TABLE was read as a DROP VIEW")
	}
}
