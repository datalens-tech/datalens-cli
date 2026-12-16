package config

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"reflect"
)

// Hash names so that profiles also remain distinct on case-insensitive filesystems.
func sessionAccount(name string) string {
	return fmt.Sprintf("session-%x", sha256.Sum256([]byte(name)))
}

func (s Store) ReadSession(name string) ([]byte, error) {
	return s.readCredential(sessionAccount(name))
}

func (s Store) SaveSession(ctx context.Context, name string, expected Profile, subjectID string, data []byte) error {
	if err := context.Cause(ctx); err != nil {
		return err
	}

	save := func(doc Document) error {
		entry, ok := doc.Profiles[name]
		if !ok || entry.AuthType != AuthBrowser || !reflect.DeepEqual(entry.Profile, expected) {
			return failure("PROFILE_CHANGED", "The profile changed. Review its settings and retry.")
		}
		return s.writeSession(ctx, name, doc.CredentialStorage, data)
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

func (s Store) writeSession(ctx context.Context, name, storage string, data []byte) error {
	creds, err := s.credentials(storage)
	if err != nil {
		return err
	}
	if err := creds.set(ctx, sessionAccount(name), data); err != nil {
		return storageError(err)
	}
	return nil
}

func (s Store) DeleteSession(ctx context.Context, name string) error {
	if err := context.Cause(ctx); err != nil {
		return err
	}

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
