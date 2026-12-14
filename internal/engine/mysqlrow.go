package engine

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
)

// A dump has to prove later that the rows it wrote are the rows that come
// back. The proof is one digest per table, computed from the values as the
// server sent them, and additive: rows may be read in any order on either
// side, so the digest cannot depend on order.
type rowDigest struct {
	sum  [sha256.Size]byte
	rows int64
}

// Add folds one row into the digest. Each field is written as a four byte
// length and its bytes, with NULL as the length that no value can have.
func (d *rowDigest) Add(row [][]byte) {
	hasher := sha256.New()
	var head [4]byte
	for _, field := range row {
		if field == nil {
			binary.BigEndian.PutUint32(head[:], ^uint32(0))
			hasher.Write(head[:])
			continue
		}
		binary.BigEndian.PutUint32(head[:], uint32(len(field)))
		hasher.Write(head[:])
		hasher.Write(field)
	}
	var rowSum [sha256.Size]byte
	hasher.Sum(rowSum[:0])
	addBytes(&d.sum, &rowSum)
	d.rows++
}

// Hex is the digest the manifest and the stream carry.
func (d *rowDigest) Hex() string { return hex.EncodeToString(d.sum[:]) }

// addBytes adds one digest to another as a 256-bit integer. Addition is
// order independent and a repeated row still changes the sum, which xor alone
// would not.
func addBytes(sum *[sha256.Size]byte, add *[sha256.Size]byte) {
	carry := 0
	for i := sha256.Size - 1; i >= 0; i-- {
		total := int(sum[i]) + int(add[i]) + carry
		sum[i] = byte(total)
		carry = total >> 8
	}
}

// mysqlBinaryTypes are written as hex, which is the only form that carries
// every byte: a blob holds bytes that are not text, and a geometry value is a
// binary structure that text cannot spell.
var mysqlBinaryTypes = map[string]bool{
	"binary": true, "varbinary": true,
	"tinyblob": true, "blob": true, "mediumblob": true, "longblob": true,
	"bit":      true,
	"geometry": true, "point": true, "linestring": true, "polygon": true,
	"multipoint": true, "multilinestring": true, "multipolygon": true,
	"geometrycollection": true, "geomcollection": true,
}

// mysqlNumberTypes are written bare. The server sends the decimal text of the
// value, which is the same text it accepts back.
var mysqlNumberTypes = map[string]bool{
	"tinyint": true, "smallint": true, "mediumint": true, "int": true, "integer": true,
	"bigint": true, "decimal": true, "numeric": true, "float": true, "double": true,
	"real": true, "year": true,
}

// appendMySQLLiteral writes one value as a SQL literal. The same connection
// charset is used on both sides, so a text value is escaped and quoted and a
// binary value is hex.
func appendMySQLLiteral(buf []byte, column mysqlColumn, value []byte) []byte {
	if value == nil {
		return append(buf, "NULL"...)
	}
	switch {
	case mysqlBinaryTypes[column.DataType]:
		buf = append(buf, 'X', '\'')
		buf = appendHex(buf, value)
		return append(buf, '\'')
	case mysqlNumberTypes[column.DataType] && numericText(value):
		return append(buf, value...)
	default:
		return appendMySQLQuoted(buf, value)
	}
}

// numericText reports whether the value is what a number column returns. A
// value that is not is quoted instead of written bare, so a surprise cannot
// turn into SQL.
func numericText(value []byte) bool {
	if len(value) == 0 {
		return false
	}
	for _, c := range value {
		switch {
		case c >= '0' && c <= '9', c == '.', c == '-', c == '+', c == 'e', c == 'E':
		default:
			return false
		}
	}
	return true
}

func appendHex(buf []byte, value []byte) []byte {
	const digits = "0123456789ABCDEF"
	for _, c := range value {
		buf = append(buf, digits[c>>4], digits[c&0x0f])
	}
	return buf
}

// appendMySQLQuoted writes a text value as a single quoted literal. The dump
// sets NO_AUTO_VALUE_ON_ZERO and nothing else in sql_mode, so a backslash is
// an escape character on both sides and no value can end the literal early.
func appendMySQLQuoted(buf []byte, value []byte) []byte {
	buf = append(buf, '\'')
	for _, c := range value {
		switch c {
		case 0:
			buf = append(buf, '\\', '0')
		case '\n':
			buf = append(buf, '\\', 'n')
		case '\r':
			buf = append(buf, '\\', 'r')
		case '\\':
			buf = append(buf, '\\', '\\')
		case '\'':
			buf = append(buf, '\\', '\'')
		case 0x1a:
			// A DOS end of file, which a Windows client would stop at.
			buf = append(buf, '\\', 'Z')
		default:
			buf = append(buf, c)
		}
	}
	return append(buf, '\'')
}

// mysqlRowsAffected is the count a restore reports for one INSERT.
func mysqlRowsAffected(result int64) int64 {
	if result < 0 {
		return 0
	}
	return result
}
