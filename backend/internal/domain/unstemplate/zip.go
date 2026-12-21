package unstemplate

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"backend/internal/contextx"
)

func (s *Service) openZip(ctx context.Context, fileID string) (string, func(), error) {
	id, err := strconv.ParseInt(strings.TrimSpace(fileID), 10, 64)
	if err != nil || id <= 0 {
		return "", nil, errors.New("invalid template file ID")
	}
	if s.assets == nil {
		return "", nil, errors.New("asset service unavailable")
	}
	subject, ok := contextx.SubjectFrom(ctx)
	if !ok || subject.UserID <= 0 {
		return "", nil, errors.New("template import requires a platform session")
	}
	item, reader, meta, err := s.assets.Open(ctx, id)
	if err != nil {
		return "", nil, err
	}
	defer reader.Close()
	if item.CreatedBy != subject.UserID {
		return "", nil, errors.New("template ZIP must be uploaded by the current user")
	}
	if item.SizeBytes > maxZipBytes || meta.SizeBytes > maxZipBytes {
		return "", nil, errors.New("template ZIP exceeds size limit")
	}
	f, err := os.CreateTemp("", "uns-template-import-*.zip")
	if err != nil {
		return "", nil, err
	}
	path := f.Name()
	okCopy := false
	defer func() {
		if !okCopy {
			_ = os.Remove(path)
		}
	}()
	n, err := io.Copy(f, io.LimitReader(reader, maxZipBytes+1))
	closeErr := f.Close()
	if err != nil {
		return "", nil, err
	}
	if closeErr != nil {
		return "", nil, closeErr
	}
	if n > maxZipBytes {
		return "", nil, errors.New("template ZIP exceeds size limit")
	}
	okCopy = true
	return path, func() { _ = os.Remove(path) }, nil
}

type parsedTemplate struct {
	path     string
	zr       *zip.ReadCloser
	files    map[string]*zip.File
	meta     Meta
	tree     Tree
	manifest Manifest
}

func (p *parsedTemplate) close() {
	if p != nil && p.zr != nil {
		_ = p.zr.Close()
	}
}

func parseTemplate(ctx context.Context, path string) (*parsedTemplate, error) {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return nil, fmt.Errorf("invalid template ZIP: %w", err)
	}
	p := &parsedTemplate{path: path, zr: zr, files: map[string]*zip.File{}}
	for _, f := range zr.File {
		name := strings.TrimPrefix(filepath.ToSlash(f.Name), "./")
		if name == "" || strings.HasSuffix(name, "/") {
			continue
		}
		if _, exists := p.files[name]; exists {
			p.close()
			return nil, fmt.Errorf("duplicate template entry %s", name)
		}
		p.files[name] = f
	}
	metaRaw, err := readTemplateEntry(p, MetaFile, 4<<20)
	if err != nil {
		p.close()
		return nil, err
	}
	if err := jsonUnmarshal(metaRaw, &p.meta); err != nil {
		p.close()
		return nil, fmt.Errorf("meta.json: %w", err)
	}
	treeRaw, err := readTemplateEntry(p, TreeFile, 64<<20)
	if err != nil {
		p.close()
		return nil, err
	}
	if err := jsonUnmarshal(treeRaw, &p.tree); err != nil {
		p.close()
		return nil, fmt.Errorf("uns.json: %w", err)
	}
	manifestRaw, err := readTemplateEntry(p, ManifestFile, 8<<20)
	if err != nil {
		p.close()
		return nil, err
	}
	if err := jsonUnmarshal(manifestRaw, &p.manifest); err != nil {
		p.close()
		return nil, fmt.Errorf("manifest: %w", err)
	}
	if err := validateMeta(p.meta); err != nil {
		p.close()
		return nil, err
	}
	if err := validateTree(p); err != nil {
		p.close()
		return nil, err
	}
	if err := validateManifest(ctx, p); err != nil {
		p.close()
		return nil, err
	}
	return p, nil
}

func readTemplateEntry(p *parsedTemplate, name string, limit int64) ([]byte, error) {
	f, ok := p.files[name]
	if !ok {
		return nil, fmt.Errorf("template entry %s is required", name)
	}
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	raw, err := io.ReadAll(io.LimitReader(rc, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > limit {
		return nil, fmt.Errorf("template entry %s exceeds size limit", name)
	}
	return raw, nil
}
