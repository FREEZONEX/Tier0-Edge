package appinstall

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"backend/internal/contextx"
	"backend/internal/domain/unsv2"
	"backend/internal/infra/privatefs"
	"backend/internal/repo"
	"github.com/google/uuid"
)

type configurationActivation struct {
	AppID             string          `json:"appId"`
	ActorID           int64           `json:"actorId"`
	PreviousReleaseID string          `json:"previousReleaseId"`
	PreviousRevision  int64           `json:"previousRevision"`
	ConfigurationRef  string          `json:"configurationRef"`
	Previous          commonAppHeader `json:"previous"`
	Next              commonAppHeader `json:"next"`
}

func (m *Management) activationPath(appID string) (string, error) {
	id, err := uuid.Parse(appID)
	if err != nil || id.String() != appID {
		return "", errors.New("Invalid App activation identity")
	}
	return filepath.Join(m.root, appID, "activation.enc"), nil
}

func (m *Management) writeActivation(value configurationActivation) error {
	name, err := m.activationPath(value.AppID)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	aead, _, err := m.runtime.configurationCipher()
	if err != nil {
		return err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err = rand.Read(nonce); err != nil {
		return err
	}
	ciphertext := aead.Seal(nonce, nonce, raw, []byte(value.AppID+"/activation/v1"))
	dir := filepath.Dir(name)
	if err = os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil || !privatefs.IsPrivate(dir, info) {
		return errors.New("App activation directory permissions invalid")
	}
	file, err := os.CreateTemp(dir, "activation-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if _, err = file.Write(ciphertext); err != nil {
		file.Close()
		return err
	}
	if err = file.Sync(); err != nil {
		file.Close()
		return err
	}
	if err = file.Close(); err != nil {
		return err
	}
	if err = os.Rename(file.Name(), name); err != nil {
		return err
	}
	return privatefs.SyncDir(dir)
}

func (m *Management) readActivation(appID string) (configurationActivation, error) {
	var value configurationActivation
	name, err := m.activationPath(appID)
	if err != nil {
		return value, err
	}
	info, err := os.Lstat(name)
	if err != nil {
		return value, err
	}
	if !info.Mode().IsRegular() || info.Size() > 128<<10 || !privatefs.IsPrivate(name, info) {
		return value, errors.New("App activation journal permissions invalid")
	}
	data, err := os.ReadFile(name)
	if err != nil {
		return value, err
	}
	aead, _, err := m.runtime.configurationCipher()
	if err != nil {
		return value, err
	}
	n := aead.NonceSize()
	if len(data) < n {
		return value, errors.New("App activation journal invalid")
	}
	raw, err := aead.Open(nil, data[:n], data[n:], []byte(appID+"/activation/v1"))
	if err != nil {
		return value, errors.New("App activation journal authentication failed")
	}
	if json.Unmarshal(raw, &value) != nil || value.AppID != appID || value.ActorID <= 0 || !configurationReference.MatchString(value.ConfigurationRef) {
		return value, errors.New("App activation journal identity invalid")
	}
	return value, nil
}

func (m *Management) clearActivation(appID string) error {
	name, err := m.activationPath(appID)
	if err != nil {
		return err
	}
	if err = os.Remove(name); err != nil && !os.IsNotExist(err) {
		return err
	}
	return privatefs.SyncDir(filepath.Dir(name))
}

// A journal is authenticated with a Backend-only key. Recovery can therefore
// compensate this already-authorized header edit without depending on the
// installer's later login session or grants. It can change only this App header.
func activationContext(ctx context.Context, value configurationActivation) context.Context {
	return contextx.WithSubject(ctx, contextx.Subject{AuthType: "session", UserID: value.ActorID, ResourceKeys: map[string]struct{}{"uns.app.manage": {}, "uns.read": {}, "uns.write": {}}})
}

func (m *Management) restoreActivationHeader(ctx context.Context, value configurationActivation) error {
	return metadataTransaction(activationContext(ctx, value), func(txctx context.Context) error {
		row, err := repo.NewUnsMetaRepo(txctx).Get(txctx, value.AppID, true, "app")
		if errors.Is(err, repo.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if row.DeletedAt != 0 || row.MountID != nil {
			return nil
		}
		var data unsv2.AppData
		if json.Unmarshal(row.Data, &data) != nil {
			return errors.New("App definition invalid during activation recovery")
		}
		// A later manual rename takes precedence. Role/grant edits are preserved.
		if data.Name != value.Next.Name || data.Description != value.Next.Description {
			return nil
		}
		data.Name, data.Description = value.Previous.Name, value.Previous.Description
		raw, err := json.Marshal(data)
		if err != nil {
			return err
		}
		_, err = m.uns.Apply(txctx, unsv2.Batch{Mode: "sync", Items: []unsv2.Change{{OpID: "app", Action: "meta.replace", Kind: "app", ID: unsv2.Identity{ID: value.AppID}, ExpectedRevision: row.Revision, Data: raw}}})
		return err
	})
}

func (m *Management) recoverActivation(ctx context.Context, appID string) error {
	value, err := m.readActivation(appID)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	row, err := repo.NewAppInstallationRepo(ctx).Get(ctx, appID)
	if err != nil {
		return err
	}
	var bundle Bundle
	if json.Unmarshal(row.Manifest, &bundle) != nil {
		return errors.New("App manifest invalid during activation recovery")
	}
	if row.Revision > value.PreviousRevision {
		if row.Revision == value.PreviousRevision+1 && bundle.ConfigurationRef != value.ConfigurationRef {
			return errors.New("App activation committed a different configuration")
		}
		// The candidate or a later explicit update has committed.
		return m.clearActivation(appID)
	}
	if row.Revision != value.PreviousRevision || row.ReleaseID != value.PreviousReleaseID {
		return errors.New("App activation journal conflicts with installation state")
	}
	if err = m.restoreActivationHeader(ctx, value); err != nil {
		return err
	}
	return m.clearActivation(appID)
}

func (m *Management) recoverActivations(ctx context.Context) error {
	entries, err := os.ReadDir(m.root)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		id, err := uuid.Parse(entry.Name())
		if err != nil || id.String() != entry.Name() {
			continue
		}
		if err = m.recoverActivation(ctx, entry.Name()); err != nil {
			return err
		}
	}
	return nil
}

func (m *Management) activateConfiguration(ctx context.Context, appID string, c *DeploymentConfiguration) (func() error, func() error, error) {
	noop := func() error { return nil }
	if c == nil {
		return noop, noop, nil
	}
	m.metadataMu.Lock()
	defer m.metadataMu.Unlock()
	if err := m.recoverActivation(ctx, appID); err != nil {
		return nil, nil, err
	}
	row, err := repo.NewUnsMetaRepo(ctx).Get(ctx, appID, false, "app")
	if err != nil {
		return nil, nil, err
	}
	var current commonAppHeader
	if json.Unmarshal(row.Data, &current) != nil {
		return nil, nil, errors.New("App definition invalid")
	}
	if current.Name == c.Name && current.Description == c.Description {
		return noop, noop, nil
	}
	installation, err := repo.NewAppInstallationRepo(ctx).Get(ctx, appID)
	if err != nil {
		return nil, nil, err
	}
	ref, err := m.runtime.saveConfiguration(appID, c)
	if err != nil {
		return nil, nil, err
	}
	actor, _ := contextx.SubjectFrom(ctx)
	journal := configurationActivation{AppID: appID, ActorID: actor.UserID, PreviousReleaseID: installation.ReleaseID, PreviousRevision: installation.Revision, ConfigurationRef: ref, Previous: current, Next: commonAppHeader{Name: c.Name, Description: c.Description}}
	if err = m.writeActivation(journal); err != nil {
		return nil, nil, err
	}
	undo := func() error {
		recovery, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		return m.recoverActivation(recovery, appID)
	}
	if err = m.applyConfigurationDetails(ctx, appID, c, row.Revision); err != nil {
		return nil, nil, errors.Join(err, undo())
	}
	return undo, func() error { return m.clearActivation(appID) }, nil
}
