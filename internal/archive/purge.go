package archive

import (
	"context"
	"fmt"
	"io"
)

// Purged is what one batch's purge proved.
type Purged struct {
	// Rows is how many rows the object holds, Deleted how many the primary
	// table stopped holding. They differ when a row was already gone.
	Rows    int64
	Deleted int64
}

// PurgeBatch deletes the rows one sealed batch holds. It reads the primary-key
// columns back from the object, so it deletes exactly the rows that were
// archived: a row that started matching the predicate after staging is not
// touched. A short object is reported, never a wide delete.
func PurgeBatch(ctx context.Context, table Table, reader *Reader, batch Batch, retries int) (Purged, error) {
	var out Purged
	pk, err := table.PrimaryKey(ctx)
	if err != nil {
		return out, err
	}
	stream, err := reader.Rows(ctx, batch.ObjectKey)
	if err != nil {
		return out, err
	}
	defer stream.Close()
	indexes, err := keyIndexes(pk, stream.Columns())
	if err != nil {
		return out, fmt.Errorf("%s: %w", batch.ObjectKey, err)
	}
	if retries <= 0 {
		retries = 1
	}
	width := len(stream.Columns())
	const chunkSize = 500
	chunk := make([][]any, 0, chunkSize)
	flush := func() error {
		if len(chunk) == 0 {
			return nil
		}
		deleted, err := withRetries(ctx, retries, func() (int64, error) {
			return table.DeleteKeys(ctx, chunk)
		})
		out.Deleted += deleted
		chunk = chunk[:0]
		return err
	}
	for {
		values := make([]any, width)
		err := stream.Next(values)
		if err == io.EOF {
			break
		}
		if err != nil {
			return out, err
		}
		out.Rows++
		row := make([]any, len(indexes))
		for i, index := range indexes {
			row[i] = values[index]
		}
		chunk = append(chunk, row)
		if len(chunk) == cap(chunk) {
			if err := flush(); err != nil {
				return out, err
			}
		}
	}
	if err := flush(); err != nil {
		return out, err
	}
	if batch.Rows > 0 && out.Rows != batch.Rows {
		return out, fmt.Errorf("object %s holds %d rows, the checkpoint sealed %d; the batch is only partly purged", batch.ObjectKey, out.Rows, batch.Rows)
	}
	return out, nil
}

// Restored is what one batch's restore counted or wrote.
type Restored struct {
	Rows     int64
	Inserted int64
}

// RestoreBatch counts the rows of one sealed batch, or writes them back with
// INSERT IGNORE when apply is set. A row the table already holds is skipped,
// so restoring twice leaves one copy.
func RestoreBatch(ctx context.Context, table *MySQLTable, reader *Reader, batch Batch, apply bool) (Restored, error) {
	var out Restored
	stream, err := reader.Rows(ctx, batch.ObjectKey)
	if err != nil {
		return out, err
	}
	defer stream.Close()
	columns := stream.Columns()
	for _, column := range columns {
		if _, ok := table.ColumnIndex(column); !ok {
			return out, fmt.Errorf("the target table has no column %q; the archive holds %v", column, columns)
		}
	}
	width := len(columns)
	const chunkSize = 500
	chunk := make([][]any, 0, chunkSize)
	flush := func() error {
		if !apply || len(chunk) == 0 {
			chunk = chunk[:0]
			return nil
		}
		inserted, err := table.InsertIgnore(ctx, columns, chunk)
		out.Inserted += inserted
		chunk = chunk[:0]
		return err
	}
	for {
		values := make([]any, width)
		err := stream.Next(values)
		if err == io.EOF {
			break
		}
		if err != nil {
			return out, err
		}
		out.Rows++
		if apply {
			chunk = append(chunk, values)
			if len(chunk) == cap(chunk) {
				if err := flush(); err != nil {
					return out, err
				}
			}
		}
	}
	if err := flush(); err != nil {
		return out, err
	}
	return out, nil
}

// keyIndexes finds the primary-key columns in a parquet object's column order.
func keyIndexes(pk PrimaryKey, columns []string) ([]int, error) {
	indexes := make([]int, len(pk))
	for i, name := range pk {
		found := -1
		for j, column := range columns {
			if column == name {
				found = j
				break
			}
		}
		if found < 0 {
			return nil, fmt.Errorf("the archive object has no primary key column %q", name)
		}
		indexes[i] = found
	}
	return indexes, nil
}
