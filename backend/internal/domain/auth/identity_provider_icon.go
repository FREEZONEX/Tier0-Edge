package auth

import (
	"bytes"
	"context"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"

	"backend/internal/domain/asset"
	"backend/internal/repo"
)

const providerIconMaxBytes = 1 << 20
const providerIconMaxDimension = 1024

func providerIconURL(p repo.IdentityProvider) string {
	if p.IconFileID == 0 {
		return ""
	}
	return fmt.Sprintf("/api/core/auth/sso/%s/icon?v=%d", p.ID, p.Revision)
}

// A provider's iconFileId is its asset reference. Only explicitly selected,
// owned raster images are publishable; arbitrary assets remain private.
func readProviderIcon(ctx context.Context, files *asset.Service, id, ownerID int64) ([]byte, string, error) {
	if files == nil {
		return nil, "", ErrIdentityProviderInvalid
	}
	item, reader, _, err := files.Open(ctx, id)
	if err != nil {
		return nil, "", err
	}
	defer reader.Close()
	if (ownerID != 0 && item.CreatedBy != ownerID) || item.SizeBytes > providerIconMaxBytes || item.ProjectID != 0 {
		return nil, "", ErrIdentityProviderInvalid
	}
	data, err := io.ReadAll(io.LimitReader(reader, providerIconMaxBytes+1))
	if err != nil || len(data) > providerIconMaxBytes {
		return nil, "", ErrIdentityProviderInvalid
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || (format != "png" && format != "jpeg") || cfg.Width < 1 || cfg.Height < 1 || cfg.Width > providerIconMaxDimension || cfg.Height > providerIconMaxDimension {
		return nil, "", ErrIdentityProviderInvalid
	}
	if _, _, err = image.Decode(bytes.NewReader(data)); err != nil {
		return nil, "", ErrIdentityProviderInvalid
	}
	return data, "image/" + format, nil
}

func (s *OIDCService) PublicProviderIcon(ctx context.Context, id string, files *asset.Service) ([]byte, string, error) {
	if s == nil || !s.enabled {
		return nil, "", repo.ErrNotFound
	}
	row, err := repo.NewIdentityProviderRepo(ctx).Get(ctx, id)
	if err != nil || !row.Enabled || row.IconFileID == 0 {
		return nil, "", repo.ErrNotFound
	}
	return readProviderIcon(ctx, files, row.IconFileID, 0)
}
