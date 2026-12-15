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

// Development builds stored plaintext sessions here. Never read them.
func (s Store) legacySessionPath(name string) string {
	return filepath.Join(s.Dir, sessionAccount(name)+".json")
}

// A profile edited by hand may no longer use browser authentication.
// Even keyring-backed sessions leave their per-profile lock on disk.
func (s Store) hasSessionFiles(name string) bool {
	base := filepath.Join(s.Dir, sessionAccount(name))
	for _, suffix := range []string{".lock", ".enc", ".json"} {
		if _, err := os.Lstat(base + suffix); !errors.Is(err, os.ErrNotExist) {
			return true
		}
	}
	return false
}

// Use a separate lock per profile. A refresh can rotate the refresh token, so
// the lock must cover the read, network request and atomic replacement.
func (s Store) lockSession(ctx context.Context, name string) (*os.File, error) {
	return s.lockCredential(ctx, sessionAccount(name))
}

func (s Store) lockCredential(ctx context.Context, account string) (*os.File, error) {
	if _, err := inspect(filepath.Clean(s.Dir), true); err != nil {
		return nil, safeIO(err, "Cannot access the configuration directory.")
	}
	path := filepath.Join(s.Dir, account+".lock")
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
	return s.readCredential(sessionAccount(name))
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
	// A successful refresh can invalidate the previous token. Finish the
	// replacement under the lock even if cancellation arrived during rotation.
	if err := s.writeSession(context.WithoutCancel(ctx), name, doc.CredentialStorage, data); err != nil {
		return err
	}
	return context.Cause(ctx)
}

// SaveLogin checks the profile again after the browser round trip. Keep the
// session locked until the account binding is visible to other commands.
func (s Store) SaveLogin(ctx context.Context, name string, expected Profile, subjectID string, data []byte) error {
	lock, err := s.lockSession(ctx, name)
	if err != nil {
		return err
	}
	defer lock.Close()
	save := func(doc Document) error {
		p, ok := doc.Profiles[name]
		if !ok || p.AuthType != AuthBrowser || !reflect.DeepEqual(p.Profile, expected) {
			return failure("PROFILE_CHANGED", "The profile changed during sign-in. Review its settings and retry.")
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
		p := doc.Profiles[name]
		p.SubjectID = subjectID
		doc.Profiles[name] = p
		return nil
	})
}

func (s Store) writeSession(ctx context.Context, name, storage string, data []byte) error {
	c, err := s.credentials(storage)
	if err != nil {
		return err
	}
	if err := c.set(ctx, sessionAccount(name), data); err != nil {
		return storageError(err)
	}
	return removePrivateFile(s.legacySessionPath(name))
}

func (s Store) DeleteSession(ctx context.Context, name string) error {
	lock, err := s.lockSession(ctx, name)
	if err != nil {
		return err
	}
	defer lock.Close()
	doc, err := s.Load()
	if err != nil {
		return err
	}
	return s.removeSession(name, doc.CredentialStorage)
}

func (s Store) removeSession(name, storage string) error {
	c, err := s.credentials(storage)
	if err != nil {
		return err
	}
	if err := c.remove(sessionAccount(name)); err != nil {
		return err
	}
	return removePrivateFile(s.legacySessionPath(name))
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
