//go:build !windows

package config

// os.CreateTemp already uses 0600 on Unix.
func restrictFile(string) error { return nil }
