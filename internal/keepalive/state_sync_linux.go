//go:build linux

package keepalive

import "os"

// Persist the rename's directory entry as well as the file contents on Linux.
func syncStateDirectory(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}
