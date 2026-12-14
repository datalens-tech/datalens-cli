package config

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// Hash names so that profiles also remain distinct on case-insensitive filesystems.
func (s Store) sessionPath(name string) string {
	return filepath.Join(s.Dir, fmt.Sprintf("session-%x.json", sha256.Sum256([]byte(name))))
}

// Use a separate lock per profile. A refresh can rotate the refresh token, so
// the lock must cover the read, network request and atomic replacement.
func (s Store) lockSession(ctx context.Context, name string) (*os.File, error) {
	if _, err := inspect(filepath.Clean(s.Dir), true); err != nil {
		return nil, safeIO(err, "Cannot access the configuration directory.")
	}
	path := s.sessionPath(name) + ".lock"
	if _, err := inspect(path, false); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, safeIO(err, "Cannot access the session lock.")
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, failure("CONFIG_IO", "Cannot open the session lock.")
	}
	for {
		if err := context.Cause(ctx); err != nil {
			file.Close()
			return nil, err
		}
		ok, err := tryLock(file)
		if err != nil {
			file.Close()
			return nil, failure("CONFIG_IO", "Cannot lock the Cloud session.")
		}
		if ok {
			return file, nil
		}
		select {
		case <-ctx.Done():
			file.Close()
			return nil, context.Cause(ctx)
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func (s Store) ReadSession(name string) ([]byte, error) {
	return readPrivateFile(s.sessionPath(name), "Cloud session")
}

// UpdateSession runs update with the current profile under the session lock.
// Returning nil leaves the saved session unchanged.
func (s Store) UpdateSession(ctx context.Context, name string, update func(Profile) ([]byte, error)) error {
	lock, err := s.lockSession(ctx, name)
	if err != nil {
		return err
	}
	defer lock.Close()
	doc, err := s.Load()
	if err != nil {
		return err
	}
	_, profile, err := Resolve(doc, name, "")
	if err != nil {
		return err
	}
	if err := context.Cause(ctx); err != nil {
		return err
	}
	data, err := update(profile)
	if err != nil || data == nil {
		return err
	}
	return writePrivateFile(ctx, s.sessionPath(name), data)
}

func (s Store) DeleteSession(ctx context.Context, name string) error {
	lock, err := s.lockSession(ctx, name)
	if err != nil {
		return err
	}
	defer lock.Close()
	return s.removeSession(name)
}

func (s Store) removeSession(name string) error {
	path := s.sessionPath(name)
	if _, err := inspect(path, false); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return safeIO(err, "Cannot access the Cloud session.")
	}
	if err := os.Remove(path); err != nil {
		return failure("CONFIG_IO", "Cannot remove the Cloud session.")
	}
	return nil
}
