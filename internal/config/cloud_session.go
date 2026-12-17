package config

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"time"
)

// Hash names so that profiles also remain distinct on case-insensitive filesystems.
func sessionAccount(name string) string {
	return fmt.Sprintf("session-%x", sha256.Sum256([]byte(name)))
}

func (s Store) lockSession(ctx context.Context, name string) (func(), error) {
	dir, err := s.directory()
	if err != nil {
		return nil, err
	}
	if _, err := inspect(dir, true); err != nil {
		return nil, safeIO(err, "Cannot access the configuration directory.")
	}

	filename := "." + sessionAccount(name) + ".lock"
	path := filepath.Join(dir, filename)
	busy := failure("SESSION_LOCKED", fmt.Sprintf(
		"Cloud session is locked. If no other DataLens CLI command is running, remove %s from the configuration directory.", filename))
	wait, cancel := context.WithTimeoutCause(ctx, 5*time.Second, busy)
	defer cancel()
	for {
		if err := context.Cause(wait); err != nil {
			return nil, err
		}
		unlock, err := tryLockFile(path)
		if err == nil {
			return unlock, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, failure("CONFIG_IO", "Cannot lock the Cloud session.")
		}
		select {
		case <-wait.Done():
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func (s Store) ReadSession(name string) ([]byte, error) {
	return s.readCredential(sessionAccount(name))
}

func (s Store) sessionCredentials(doc Document, name string, expected Profile) (credentials, error) {
	entry, ok := doc.Profiles[name]
	if !ok || entry.AuthType != AuthBrowser || !reflect.DeepEqual(entry.Profile, expected) {
		return credentials{}, failure("PROFILE_CHANGED", "The profile changed. Review its settings and retry.")
	}
	return s.credentials(doc.CredentialStorage)
}

func (s Store) SaveSession(ctx context.Context, name string, expected Profile, subjectID string, data []byte) error {
	unlock, err := s.lockSession(ctx, name)
	if err != nil {
		return err
	}
	defer unlock()

	save := func(doc Document) error {
		creds, err := s.sessionCredentials(doc, name, expected)
		if err != nil {
			return err
		}
		if err := creds.set(ctx, sessionAccount(name), data); err != nil {
			return storageError(err)
		}
		return nil
	}

	if expected.SubjectID != "" {
		doc, err := s.Load()
		if err != nil {
			return err
		}
		return save(doc)
	}

	return s.mutate(ctx, func(doc *Document) error {
		if err := save(*doc); err != nil {
			return err
		}
		entry := doc.Profiles[name]
		entry.SubjectID = subjectID
		doc.Profiles[name] = entry
		return nil
	})
}

// A refresh that finishes after logout must not recreate the session.
func (s Store) SaveRefreshedSession(ctx context.Context, name string, expected Profile, updated []byte) (bool, error) {
	unlock, err := s.lockSession(ctx, name)
	if err != nil {
		return false, err
	}
	defer unlock()

	doc, err := s.Load()
	if err != nil {
		return false, err
	}
	creds, err := s.sessionCredentials(doc, name, expected)
	if err != nil {
		return false, err
	}
	account := sessionAccount(name)
	current, err := creds.get(account)
	if err != nil {
		return false, storageError(err)
	}
	if current == nil {
		return false, nil
	}
	if err := creds.set(ctx, account, updated); err != nil {
		return false, storageError(err)
	}
	return true, nil
}

func (s Store) DeleteSession(ctx context.Context, name string) error {
	unlock, err := s.lockSession(ctx, name)
	if err != nil {
		return err
	}
	defer unlock()

	doc, err := s.Load()
	if err != nil {
		return err
	}
	return s.removeSession(name, doc.CredentialStorage)
}

func (s Store) removeSession(name, storage string) error {
	creds, err := s.credentials(storage)
	if err != nil {
		return err
	}
	return creds.remove(sessionAccount(name))
}

func removePrivateFile(path string) error {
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
