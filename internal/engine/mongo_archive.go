package engine

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"fmt"
	"io"
)

const mongoArchiveMagic uint32 = 0x8199e26d

// readMongoArchiveSource reads the archive prelude up to the first database
// name so a restore can rename the namespace to another database. The bytes it
// consumed are returned as prefix and the rest stays in the gzip reader, so
// the whole restore remains one stream without a staging file.
func readMongoArchiveSource(input io.Reader) (*gzip.Reader, string, []byte, error) {
	gz, err := gzip.NewReader(input)
	if err != nil {
		return nil, "", nil, fmt.Errorf("read mongo archive: %w", err)
	}
	fail := func(err error) (*gzip.Reader, string, []byte, error) {
		_ = gz.Close()
		return nil, "", nil, fmt.Errorf("read mongo archive: %w", err)
	}
	var magic [4]byte
	if _, err := io.ReadFull(gz, magic[:]); err != nil {
		return fail(err)
	}
	if binary.LittleEndian.Uint32(magic[:]) != mongoArchiveMagic {
		return fail(fmt.Errorf("magic does not match a mongodump archive"))
	}
	var prefix bytes.Buffer
	prefix.Write(magic[:])
	for documents := 0; documents < 1024; documents++ {
		var lengthBytes [4]byte
		_, err := io.ReadFull(gz, lengthBytes[:])
		if err == io.EOF {
			return gz, "", prefix.Bytes(), nil
		}
		if err != nil {
			return fail(err)
		}
		length := int(int32(binary.LittleEndian.Uint32(lengthBytes[:])))
		if length < 5 || length > 64<<20 {
			return fail(fmt.Errorf("metadata document length %d is invalid", length))
		}
		document := make([]byte, length)
		copy(document, lengthBytes[:])
		if _, err := io.ReadFull(gz, document[4:]); err != nil {
			return fail(err)
		}
		prefix.Write(document)
		name, err := bsonStringField(document, "db")
		if err != nil {
			return fail(err)
		}
		if name != "" {
			return gz, name, prefix.Bytes(), nil
		}
	}
	return fail(fmt.Errorf("archive prelude holds no database"))
}

// bsonStringField reads one top-level string field from a BSON document.
func bsonStringField(document []byte, field string) (string, error) {
	if len(document) < 5 {
		return "", fmt.Errorf("bson document is too short")
	}
	length := int(int32(binary.LittleEndian.Uint32(document[:4])))
	if length != len(document) || document[length-1] != 0 {
		return "", fmt.Errorf("bson document length does not match")
	}
	index := 4
	limit := length - 1
	for index < limit {
		kind := document[index]
		index++
		end := bytes.IndexByte(document[index:limit], 0)
		if end < 0 {
			return "", fmt.Errorf("bson field name is not terminated")
		}
		name := string(document[index : index+end])
		index += end + 1
		if kind == 0x02 {
			if index+4 > limit {
				return "", fmt.Errorf("bson string length is missing")
			}
			size := int(int32(binary.LittleEndian.Uint32(document[index : index+4])))
			index += 4
			if size < 1 || index+size > limit {
				return "", fmt.Errorf("bson string value is truncated")
			}
			value := string(document[index : index+size-1])
			index += size
			if name == field {
				return value, nil
			}
			continue
		}
		next, err := skipBSONValue(document, index, kind, limit)
		if err != nil {
			return "", err
		}
		index = next
	}
	return "", nil
}

func skipBSONValue(document []byte, index int, kind byte, limit int) (int, error) {
	need := func(count int) error {
		if count < 0 || index+count > limit {
			return fmt.Errorf("bson value of type 0x%02x is truncated", kind)
		}
		return nil
	}
	stringValue := func() error {
		if index+4 > limit {
			return fmt.Errorf("bson string length is missing")
		}
		size := int(int32(binary.LittleEndian.Uint32(document[index : index+4])))
		if size < 1 || index+4+size > limit {
			return fmt.Errorf("bson string value is truncated")
		}
		index += 4 + size
		return nil
	}
	cstring := func() error {
		end := bytes.IndexByte(document[index:limit], 0)
		if end < 0 {
			return fmt.Errorf("bson cstring is not terminated")
		}
		index += end + 1
		return nil
	}
	switch kind {
	case 0x01:
		if err := need(8); err != nil {
			return 0, err
		}
		index += 8
	case 0x02, 0x0D, 0x0E:
		if err := stringValue(); err != nil {
			return 0, err
		}
	case 0x03, 0x04:
		if err := need(4); err != nil {
			return 0, err
		}
		size := int(int32(binary.LittleEndian.Uint32(document[index : index+4])))
		if size < 5 || index+size > limit {
			return 0, fmt.Errorf("bson subdocument is truncated")
		}
		index += size
	case 0x05:
		if err := need(5); err != nil {
			return 0, err
		}
		size := int(int32(binary.LittleEndian.Uint32(document[index : index+4])))
		if size < 0 || index+5+size > limit {
			return 0, fmt.Errorf("bson binary value is truncated")
		}
		index += 5 + size
	case 0x06, 0x0A, 0xFF, 0x7F:
	case 0x07:
		if err := need(12); err != nil {
			return 0, err
		}
		index += 12
	case 0x08:
		if err := need(1); err != nil {
			return 0, err
		}
		index++
	case 0x09, 0x11, 0x12:
		if err := need(8); err != nil {
			return 0, err
		}
		index += 8
	case 0x0B:
		if err := cstring(); err != nil {
			return 0, err
		}
		if err := cstring(); err != nil {
			return 0, err
		}
	case 0x0C:
		if err := stringValue(); err != nil {
			return 0, err
		}
		if err := need(12); err != nil {
			return 0, err
		}
		index += 12
	case 0x0F:
		if err := need(4); err != nil {
			return 0, err
		}
		size := int(int32(binary.LittleEndian.Uint32(document[index : index+4])))
		if size < 5 || index+size > limit {
			return 0, fmt.Errorf("bson code with scope is truncated")
		}
		index += size
	case 0x10:
		if err := need(4); err != nil {
			return 0, err
		}
		index += 4
	case 0x13:
		if err := need(16); err != nil {
			return 0, err
		}
		index += 16
	default:
		return 0, fmt.Errorf("bson type 0x%02x is not supported", kind)
	}
	return index, nil
}
