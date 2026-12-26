//go:build !linux

package keepalive

// Non-Linux platforms support development tests, not production monitoring.
func syncStateDirectory(string) error { return nil }
