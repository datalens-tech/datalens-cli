package config

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"time"
	"uuid"
)

func sessionAccount(id uuid.UUID) string {
	return "session-" + id.String()
}

func (s Store) lockSession(ctx context.Context, id uuid.UUID) (func(), error) {
	dir, err := s.directory()
	if err != nil {
		return nil, err
	}
	if _, err := inspect(dir, true); err != nil {
		return nil, safeIO(err, "Cannot access the configuration directory.")
	}

	filename := "." + sessionAccount(id) + ".lock"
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
	doc, err := s.Load()
	if err != nil {
		return nil, err
	}
	id := doc.Profiles[name].ProfileID
	if id == uuid.Nil() {
		return nil, nil
	}
	return s.credentials(doc.State).read(sessionAccount(id))
}

func (s Store) sessionCredentials(doc Document, name string, expected Profile) (credentials, error) {
	entry, ok := doc.Profiles[name]
	if !ok || entry.AuthType != AuthOAuth || !reflect.DeepEqual(entry.Profile, expected) {
		return credentials{}, failure("PROFILE_CHANGED", "The profile changed. Review its settings and retry.")
	}
	return s.credentials(doc.State), nil
}

func (s Store) SaveSession(ctx context.Context, name string, expected Profile, binding ProfileState, data []byte) error {
	if binding.ProfileID == uuid.Nil() || !ValidSubjectID(binding.SubjectID) ||
		(expected.ProfileID != uuid.Nil() && (expected.ProfileID != binding.ProfileID || expected.SubjectID != binding.SubjectID)) {
		return failure("PROFILE_CHANGED", "The profile binding changed. Review its settings and retry.")
	}
	unlock, err := s.lockSession(ctx, binding.ProfileID)
	if err != nil {
		return err
	}
	defer unlock()

	account := sessionAccount(binding.ProfileID)
	var written *credentials
	var previous []byte
	save := func(doc Document) error {
		creds, err := s.sessionCredentials(doc, name, expected)
		if err != nil {
			return err
		}
		// A mode change replaces an existing session before state.json is committed.
		if expected.ProfileID != uuid.Nil() && expected.ProfileState != binding {
			previous, err = creds.read(account)
			if err != nil {
				return err
			}
		}
		if err := creds.set(ctx, account, data); err != nil {
			return storageError(err)
		}
		written = &creds
		return nil
	}

	if expected.ProfileState == binding {
		doc, err := s.Load()
		if err != nil {
			return err
		}
		return save(doc)
	}

	err = s.mutateState(ctx, func(doc *Document) error {
		if err := save(*doc); err != nil {
			return err
		}
		if doc.Bindings == nil {
			doc.Bindings = make(map[string]ProfileState)
		}
		doc.Bindings[name] = binding
		return nil
	})
	if err != nil && written != nil {
		if previous == nil {
			return errors.Join(err, written.remove(account))
		}
		if restoreErr := written.set(context.WithoutCancel(ctx), account, previous); restoreErr != nil {
			return errors.Join(err, storageError(restoreErr))
		}
	}
	return err
}

// A refresh that finishes after logout must not recreate the session.
func (s Store) SaveRefreshedSession(ctx context.Context, name string, expected Profile, updated []byte) (bool, error) {
	unlock, err := s.lockSession(ctx, expected.ProfileID)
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
	account := sessionAccount(expected.ProfileID)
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
	doc, err := s.Load()
	if err != nil {
		return err
	}
	id := doc.Profiles[name].ProfileID
	if id == uuid.Nil() {
		return nil
	}
	unlock, err := s.lockSession(ctx, id)
	if err != nil {
		return err
	}
	defer unlock()
	return s.credentials(doc.State).remove(sessionAccount(id))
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
