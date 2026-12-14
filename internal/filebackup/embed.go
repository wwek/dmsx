//go:build resticembed

package filebackup

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"os"
	"path/filepath"

	"dmsx/internal/scratch"
)

// The release build carries the official restic binary, so a machine needs
// nothing installed. scripts/package.sh downloads it, checks it against the
// release's SHA256SUMS and leaves it here before the build.
//
//go:embed restic
var resticBinary []byte

// bundledRestic unpacks the embedded binary once into the data directory and
// returns that path. The name carries the first bytes of the checksum, so a
// second build's binary lands beside the first instead of over it.
func bundledRestic() (string, error) {
	sum := sha256.Sum256(resticBinary)
	dir, err := scratch.Tools()
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, "restic-"+hex.EncodeToString(sum[:8]))
	if _, err := os.Stat(path); err == nil {
		return path, nil
	}
	temporary := path + ".tmp"
	if err := os.WriteFile(temporary, resticBinary, 0o755); err != nil {
		return "", err
	}
	if err := os.Chmod(temporary, 0o755); err != nil {
		os.Remove(temporary)
		return "", err
	}
	if err := os.Rename(temporary, path); err != nil {
		os.Remove(temporary)
		return "", err
	}
	return path, nil
}
