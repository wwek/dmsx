//go:build !resticembed

package filebackup

import "errors"

// bundledRestic reports that this build carries no restic. A build from source
// has none: only the release an operator downloads does.
func bundledRestic() (string, error) {
	return "", errors.New("this build carries no restic")
}
