package engine

import (
	"io"
	"strings"
	"testing"
)

func readStatements(t *testing.T, script string) []string {
	t.Helper()
	reader := newScriptReader(strings.NewReader(script))
	var statements []string
	for {
		statement, err := reader.Next()
		if err == io.EOF {
			return statements
		}
		if err != nil {
			t.Fatalf("%v", err)
		}
		statements = append(statements, statement)
	}
}

func TestScriptSplitsStatementsOnTheDelimiter(t *testing.T) {
	got := readStatements(t, "SELECT 1; SELECT 2;\nSELECT 3")
	want := []string{"SELECT 1", "SELECT 2", "SELECT 3"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("statements %q", got)
	}
}

// A semicolon inside a value belongs to the value. A dump of a column that
// holds a semicolon is the common case, not an edge case.
func TestScriptKeepsDelimitersInsideQuotes(t *testing.T) {
	got := readStatements(t, "INSERT INTO t VALUES ('a;b');INSERT INTO t VALUES (\"c;d\");")
	if len(got) != 2 {
		t.Fatalf("statements %q", got)
	}
	if !strings.Contains(got[0], "'a;b'") || !strings.Contains(got[1], `"c;d"`) {
		t.Fatalf("statements %q", got)
	}
}

// A backslash escapes the next byte, including a quote and a newline, so an
// escaped quote cannot end the string.
func TestScriptHandlesEscapedQuotes(t *testing.T) {
	got := readStatements(t, `INSERT INTO t VALUES ('it\'s; fine');INSERT INTO t VALUES ('two''s; fine');`)
	if len(got) != 2 {
		t.Fatalf("statements %q", got)
	}
	if !strings.HasSuffix(got[0], `('it\'s; fine')`) {
		t.Fatalf("first statement %q", got[0])
	}
	if !strings.HasSuffix(got[1], `('two''s; fine')`) {
		t.Fatalf("doubled quote %q", got[1])
	}
}

func TestScriptKeepsABacktickIdentifierWhole(t *testing.T) {
	got := readStatements(t, "INSERT INTO `we;ird` VALUES (1);SELECT 2;")
	if len(got) != 2 || !strings.Contains(got[0], "`we;ird`") {
		t.Fatalf("statements %q", got)
	}
}

// A routine body holds semicolons. The client switches the delimiter for it and
// the reader has to follow, otherwise the body arrives in pieces.
func TestScriptHonoursTheDelimiterCommand(t *testing.T) {
	script := "DELIMITER ;;\n" +
		"CREATE PROCEDURE p()\nBEGIN\n  SELECT 1;\n  SELECT 2;\nEND;;\n" +
		"DELIMITER ;\n" +
		"SELECT 3;\n"
	got := readStatements(t, script)
	if len(got) != 2 {
		t.Fatalf("statements %q", got)
	}
	if !strings.Contains(got[0], "SELECT 1;") || !strings.Contains(got[0], "SELECT 2;") {
		t.Fatalf("routine %q", got[0])
	}
	if got[1] != "SELECT 3" {
		t.Fatalf("statement after the routine %q", got[1])
	}
}

func TestScriptDropsCommentsAndKeepsVersionComments(t *testing.T) {
	script := "-- a comment; with a semicolon\n" +
		"# another; one\n" +
		"/* a block; comment */\n" +
		"/*!40101 SET NAMES utf8mb4 */;\n" +
		"SELECT 1;\n"
	got := readStatements(t, script)
	if len(got) != 2 {
		t.Fatalf("statements %q", got)
	}
	if !strings.Contains(got[0], "SET NAMES utf8mb4") {
		t.Fatalf("version comment %q", got[0])
	}
	if got[1] != "SELECT 1" {
		t.Fatalf("statement %q", got[1])
	}
}

// MySQL takes "--" as a comment only when a space follows, so an expression
// with two minus signs is not a comment.
func TestScriptKeepsDoubleMinusWithoutSpace(t *testing.T) {
	got := readStatements(t, "SELECT 1--2;\nSELECT 3;\n")
	if len(got) != 2 || got[0] != "SELECT 1--2" {
		t.Fatalf("statements %q", got)
	}
}

func TestScriptReadsDirectives(t *testing.T) {
	script := "-- dmsx:table {\"table\":\"t\",\"rows\":2}\nSELECT 1;\n-- dmsx:end {\"rows\":2}\n"
	reader := newScriptReader(strings.NewReader(script))
	type directive struct{ kind, body string }
	var seen []directive
	reader.Directive = func(kind, body string) { seen = append(seen, directive{kind, body}) }
	for {
		if _, err := reader.Next(); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
	}
	if len(seen) != 2 || seen[0].kind != "table" || !strings.Contains(seen[0].body, `"rows":2`) || seen[1].kind != "end" {
		t.Fatalf("directives %+v", seen)
	}
}

// An unterminated quote is a broken script, not an empty one.
func TestScriptRejectsAnUnterminatedString(t *testing.T) {
	reader := newScriptReader(strings.NewReader("INSERT INTO t VALUES ('oops);\n"))
	if _, err := reader.Next(); err == nil {
		t.Fatal("an unterminated string was accepted")
	}
}
