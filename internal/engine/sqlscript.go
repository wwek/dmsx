package engine

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"strings"
)

// scriptReader yields the statements of a SQL script the way the mysql client
// reads them: DELIMITER changes the end of a statement, a quoted string or an
// identifier stays together across it, and comments are dropped — except the
// dmsx directives, which are handed to Directive.
//
// The reader is what lets dmsx restore its own dump without a client: a
// routine body holds semicolons, and a plain split on ";" would cut it into
// pieces it cannot run.
type scriptReader struct {
	reader    *bufio.Reader
	delim     string
	delimiter []byte
	buffer    []byte
	onlySpace bool
	line      int
	eof       bool
	err       error
	// Directive receives the body of a "-- dmsx:..." line as it is read.
	Directive func(kind, body string)
}

func newScriptReader(input io.Reader) *scriptReader {
	return &scriptReader{
		reader:    bufio.NewReaderSize(input, 128<<10),
		delim:     ";",
		delimiter: []byte(";"),
		onlySpace: true,
		line:      1,
	}
}

// Line is the line the next statement starts on, for an error message.
func (s *scriptReader) Line() int { return s.line }

// Err is a read error the byte loop could only record.
func (s *scriptReader) Err() error { return s.err }

// Next returns the next statement, or io.EOF. A trailing statement without a
// delimiter is returned once, because the client runs that too.
func (s *scriptReader) Next() (string, error) {
	if s.err != nil {
		return "", s.err
	}
	if s.eof {
		return "", io.EOF
	}
	s.buffer = s.buffer[:0]
	s.onlySpace = true
	started := s.line
	for {
		c, err := s.reader.ReadByte()
		if err != nil {
			if err != io.EOF {
				s.err = err
				return "", err
			}
			s.eof = true
			if statement := cleanStatement(s.buffer); statement != "" {
				return statement, nil
			}
			return "", io.EOF
		}
		if c == '\n' {
			s.line++
		}
		if s.onlySpace && (c == 'd' || c == 'D') {
			if err := s.reader.UnreadByte(); err != nil {
				s.err = err
				return "", err
			}
			if handled, err := s.readDelimiterCommand(); err != nil {
				s.err = err
				return "", err
			} else if handled {
				s.buffer = s.buffer[:0]
				continue
			}
			// The byte is where it was; read it again instead of guessing.
			if c, err = s.reader.ReadByte(); err != nil {
				s.err = err
				return "", err
			}
		}
		switch c {
		case '\'':
			s.buffer = append(s.buffer, c)
			if err := s.readQuoted('\''); err != nil {
				return "", s.at(started, err)
			}
			continue
		case '"':
			s.buffer = append(s.buffer, c)
			if err := s.readQuoted('"'); err != nil {
				return "", s.at(started, err)
			}
			continue
		case '`':
			s.buffer = append(s.buffer, c)
			if err := s.readIdentifier(); err != nil {
				return "", s.at(started, err)
			}
			continue
		case '#':
			if err := s.readLineComment(); err != nil {
				return "", s.at(started, err)
			}
			continue
		case '-':
			handled, err := s.readDashComment()
			if err != nil {
				return "", s.at(started, err)
			}
			if handled {
				continue
			}
		case '/':
			handled, err := s.readSlashComment()
			if err != nil {
				return "", s.at(started, err)
			}
			if handled {
				continue
			}
		}
		if c != ' ' && c != '\t' && c != '\r' && c != '\n' {
			s.onlySpace = false
		}
		s.buffer = append(s.buffer, c)
		if !bytes.HasSuffix(s.buffer, s.delimiter) {
			continue
		}
		statement := cleanStatement(s.buffer[:len(s.buffer)-len(s.delimiter)])
		s.buffer = s.buffer[:0]
		s.onlySpace = true
		if statement == "" {
			continue
		}
		return statement, nil
	}
}

func (s *scriptReader) at(line int, err error) error {
	if err == io.EOF {
		return fmt.Errorf("line %d: the script ends inside a quoted string", line)
	}
	return fmt.Errorf("line %d: %w", line, err)
}

// readQuoted copies a quoted string with its escape sequences. Doubling a
// quote stands for the quote itself, and a backslash escapes the byte after
// it, which is what the dump writes and what a client reads.
func (s *scriptReader) readQuoted(quote byte) error {
	for {
		c, err := s.reader.ReadByte()
		if err != nil {
			return err
		}
		if c == '\n' {
			s.line++
		}
		s.buffer = append(s.buffer, c)
		if c == '\\' {
			escaped, err := s.reader.ReadByte()
			if err != nil {
				return err
			}
			if escaped == '\n' {
				s.line++
			}
			s.buffer = append(s.buffer, escaped)
			continue
		}
		if c != quote {
			continue
		}
		next, err := s.reader.Peek(1)
		if err == nil && next[0] == quote {
			s.buffer = append(s.buffer, quote)
			_, _ = s.reader.ReadByte()
			continue
		}
		return nil
	}
}

// readIdentifier copies a backtick quoted name. A backtick is doubled to stand
// for itself and a backslash is not an escape inside one.
func (s *scriptReader) readIdentifier() error {
	for {
		c, err := s.reader.ReadByte()
		if err != nil {
			return err
		}
		if c == '\n' {
			s.line++
		}
		s.buffer = append(s.buffer, c)
		if c != '`' {
			continue
		}
		next, err := s.reader.Peek(1)
		if err == nil && next[0] == '`' {
			s.buffer = append(s.buffer, '`')
			_, _ = s.reader.ReadByte()
			continue
		}
		return nil
	}
}

// readDashComment consumes "-- ..." and reports that it did. MySQL only takes
// the two dashes as a comment when a space, a tab or the end of the line
// follows, so an expression such as 1--2 stays an expression.
func (s *scriptReader) readDashComment() (bool, error) {
	next, err := s.reader.Peek(2)
	if err != nil || len(next) < 2 || next[0] != '-' {
		return false, nil
	}
	if next[1] != ' ' && next[1] != '\t' && next[1] != '\r' && next[1] != '\n' {
		return false, nil
	}
	_, _ = s.reader.Discard(2)
	return true, s.readLineComment()
}

// readSlashComment consumes a block comment and reports that it did. A version
// comment "/*!50701 ... */" is not a comment to the client: its content runs
// as SQL, so the content is kept and the markers and version are dropped.
func (s *scriptReader) readSlashComment() (bool, error) {
	next, err := s.reader.Peek(2)
	if err != nil || len(next) < 2 || next[0] != '*' {
		return false, nil
	}
	_, _ = s.reader.Discard(1) // the '*'
	if next[1] == '!' {
		return true, s.readVersionComment()
	}
	for {
		c, err := s.reader.ReadByte()
		if err != nil {
			return true, err
		}
		if c == '\n' {
			s.line++
		}
		if c != '*' {
			continue
		}
		closing, err := s.reader.Peek(1)
		if err != nil {
			return true, err
		}
		if closing[0] == '/' {
			_, _ = s.reader.ReadByte()
			return true, nil
		}
	}
}

// readVersionComment keeps the SQL of a version comment. The version number
// says which server the content is for; the server that runs it has already
// decided, so the number is dropped.
func (s *scriptReader) readVersionComment() error {
	if _, err := s.reader.Discard(1); err != nil { // the '!'
		return err
	}
	for {
		next, err := s.reader.Peek(1)
		if err != nil {
			return err
		}
		if next[0] < '0' || next[0] > '9' {
			break
		}
		_, _ = s.reader.ReadByte()
	}
	s.buffer = append(s.buffer, ' ')
	for {
		c, err := s.reader.ReadByte()
		if err != nil {
			return err
		}
		if c == '\n' {
			s.line++
		}
		if c != '*' {
			s.buffer = append(s.buffer, c)
			continue
		}
		closing, err := s.reader.Peek(1)
		if err != nil {
			return err
		}
		if closing[0] == '/' {
			_, _ = s.reader.ReadByte()
			return nil
		}
		s.buffer = append(s.buffer, c)
	}
}

// readLineComment drops the rest of the line and hands a dmsx directive to the
// restore.
func (s *scriptReader) readLineComment() error {
	var body []byte
	for {
		c, err := s.reader.ReadByte()
		if err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
		if c == '\n' {
			s.line++
			break
		}
		body = append(body, c)
	}
	if s.Directive == nil {
		return nil
	}
	text := strings.TrimSpace(string(body))
	kind, value, ok := strings.Cut(text, " ")
	if !ok || !strings.HasPrefix(kind, "dmsx:") {
		return nil
	}
	s.Directive(strings.TrimPrefix(kind, "dmsx:"), strings.TrimSpace(value))
	return nil
}

// readDelimiterCommand reads "DELIMITER x" at the start of a statement and
// switches what ends one. It reports whether the bytes were that command.
func (s *scriptReader) readDelimiterCommand() (bool, error) {
	word, err := s.reader.Peek(9)
	if err != nil || len(word) < 9 || !strings.EqualFold(string(word), "delimiter") {
		return false, nil
	}
	next, err := s.reader.Peek(10)
	if err != nil || len(next) < 10 || (next[9] != ' ' && next[9] != '\t') {
		return false, nil
	}
	_, _ = s.reader.Discard(9)
	var rest []byte
	for {
		c, err := s.reader.ReadByte()
		if err != nil {
			break
		}
		if c == '\n' {
			s.line++
			break
		}
		if c == '\r' {
			continue
		}
		rest = append(rest, c)
	}
	if delimiter := strings.TrimSpace(string(rest)); delimiter != "" {
		s.delim = delimiter
		s.delimiter = []byte(delimiter)
	}
	return true, nil
}

// cleanStatement trims a statement and drops the one that holds nothing.
func cleanStatement(buffer []byte) string {
	return strings.TrimSpace(string(buffer))
}
