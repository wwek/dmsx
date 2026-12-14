package archive

import (
	"encoding/json"
	"time"
)

// Manifest names every sealed batch of one staging pass. It is the unit the
// purge stage reads, so "which rows may be deleted" is a file, not a query
// that is re-evaluated against a table that kept changing.
type Manifest struct {
	Version  int    `json:"version"`
	JobID    string `json:"jobId"`
	Database string `json:"database"`
	Table    string `json:"table"`
	Where    string `json:"where"`
	Year     int    `json:"year"`
	Stamp    string `json:"stamp"`
	// Complete is true when the pass reached the end of the predicate without
	// stopping. A partial run cannot be purged.
	Complete    bool      `json:"complete"`
	Batches     []Batch   `json:"batches"`
	Rows        int64     `json:"rows"`
	CreatedAt   time.Time `json:"createdAt"`
	Consistency string    `json:"consistency"`
}

// ManifestName is the file name of a run's manifest.
const ManifestName = "manifest.json"

func BuildManifest(jobID, database, table, where string, year int, stamp string, complete bool, batches []Batch, at time.Time) Manifest {
	manifest := Manifest{
		Version:     1,
		JobID:       jobID,
		Database:    database,
		Table:       table,
		Where:       where,
		Year:        year,
		Stamp:       stamp,
		Complete:    complete,
		Batches:     append([]Batch(nil), batches...),
		CreatedAt:   at.UTC(),
		Consistency: "each batch was uploaded and its remote MD5 matched before the next batch was read; the batches were not read at one instant",
	}
	for _, batch := range batches {
		manifest.Rows += batch.Rows
	}
	return manifest
}

func (m Manifest) JSON() ([]byte, error) {
	body, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(body, '\n'), nil
}

// Unsealed lists the batches a manifest cannot account for: a batch record
// without its object is not a reason to delete rows.
func (m Manifest) Unsealed() []Batch {
	var missing []Batch
	for _, batch := range m.Batches {
		if batch.ObjectKey == "" || batch.MD5 == "" {
			missing = append(missing, batch)
		}
	}
	return missing
}
