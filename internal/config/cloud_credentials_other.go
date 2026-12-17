//go:build !linux && !windows && !darwin

package config

func platformUnavailable(error) bool {
	return false
}
