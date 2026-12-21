package appinstall

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"

	"backend/internal/contextx"
	domainlicense "backend/internal/domain/license"
	"backend/internal/domain/unsv2"
	"backend/internal/infra/filestore"
	"backend/internal/repo"
)

// OpenMedia serves only the selected installation's bound image after the same
// membership and App-role checks used by its catalog and authenticated gateway.
func (m *Management) OpenMedia(ctx context.Context, appID, kind string) (repo.AssetFile, io.ReadCloser, filestore.FileMeta, error) {
	var empty repo.AssetFile
	var meta filestore.FileMeta
	actor, ok := contextx.SubjectFrom(ctx)
	if !ok || actor.AuthType != "session" || actor.MCPRestricted || !domainlicense.Default().CapabilityAllowed("app") {
		return empty, nil, meta, forbiddenRequest("App image access is forbidden")
	}
	member, err := repo.IsActiveWorkspaceMember(ctx, actor.UserID)
	if err != nil {
		return empty, nil, meta, err
	}
	if !member {
		return empty, nil, meta, forbiddenRequest("App image access is forbidden")
	}
	definition, err := repo.NewUnsMetaRepo(ctx).Get(ctx, appID, false, "app")
	if err != nil {
		return empty, nil, meta, err
	}
	var data unsv2.AppData
	if json.Unmarshal(definition.Data, &data) != nil || definition.MountID != nil || !unsv2.IsNativeAppEntry(appID, data) {
		return empty, nil, meta, forbiddenRequest("App image access is forbidden")
	}
	if !sessionPermission(ctx, "uns.app.manage") {
		if _, err = unsv2.ResolveNativeAppRoles(ctx, appID, actor.UserID); err != nil {
			if errors.Is(err, unsv2.ErrNativeAppAccess) {
				err = forbiddenRequest("App image access is forbidden")
			}
			return empty, nil, meta, err
		}
	}
	row, err := repo.NewAppInstallationRepo(ctx).Get(ctx, appID)
	if err != nil {
		return empty, nil, meta, err
	}
	bundle, err := m.installedBundle(row)
	if err != nil {
		return empty, nil, meta, err
	}
	if err = m.runtime.loadConfiguration(&bundle, appID); err != nil {
		return empty, nil, meta, err
	}
	id := ""
	switch kind {
	case "icon":
		id = bundle.Configuration.IconAssetID
	case "cover":
		id = bundle.Configuration.CoverAssetID
	default:
		return empty, nil, meta, repo.ErrNotFound
	}
	numeric, err := strconv.ParseInt(id, 10, 64)
	if err != nil || numeric <= 0 {
		return empty, nil, meta, repo.ErrNotFound
	}
	ownerType, err := appMediaOwnerType(appID)
	if err != nil {
		return empty, nil, meta, err
	}
	if _, err = repo.NewAssetRepo(ctx).GetAssetFileByOwner(ctx, numeric, ownerType, 0); err != nil {
		return empty, nil, meta, err
	}
	item, reader, meta, err := m.assets.Open(ctx, numeric)
	if err != nil {
		return empty, nil, meta, err
	}
	buffered := bufio.NewReader(reader)
	header, readErr := buffered.Peek(512)
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		reader.Close()
		return empty, nil, meta, readErr
	}
	contentType := http.DetectContentType(header)
	if contentType != "image/png" && contentType != "image/jpeg" {
		reader.Close()
		return empty, nil, meta, invalidRequest("App image content is invalid")
	}
	item.ContentType, meta.ContentType = contentType, contentType
	return item, struct {
		io.Reader
		io.Closer
	}{Reader: buffered, Closer: reader}, meta, nil
}
