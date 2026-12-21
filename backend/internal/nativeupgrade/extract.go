package nativeupgrade

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// ExtractRun reads the exact, already digest-verified release archive. It never
// executes the self-extracting package's shell, scripts, or embedded programs.
func ExtractRun(file, destination string) error {
	f, e := os.Open(file)
	if e != nil {
		return e
	}
	defer f.Close()
	r := bufio.NewReader(f)
	found := false
	for n := 0; n < 1000; n++ {
		line, e := r.ReadString('\n')
		if e != nil {
			return e
		}
		if strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r") == "__TIER0_ARCHIVE__" {
			found = true
			break
		}
	}
	if !found {
		return errors.New("UPGRADE_ARCHIVE_INVALID")
	}
	g, e := gzip.NewReader(r)
	if e != nil {
		return e
	}
	defer g.Close()
	archive := tar.NewReader(g)
	if e = os.Mkdir(destination, 0755); e != nil {
		return e
	}
	type link struct {
		name, target string
		hard         bool
	}
	var links []link
	var total int64
	for count := 0; ; count++ {
		if count > 250000 {
			return errors.New("UPGRADE_ARCHIVE_TOO_LARGE")
		}
		h, e := archive.Next()
		if e == io.EOF {
			break
		}
		if e != nil {
			return e
		}
		name := path.Clean(h.Name)
		if name == "payload" && h.Typeflag == tar.TypeDir {
			continue
		}
		if !strings.HasPrefix(name, "payload/") {
			return errors.New("UPGRADE_ARCHIVE_INVALID")
		}
		name = strings.TrimPrefix(name, "payload/")
		if !filepath.IsLocal(filepath.FromSlash(name)) || strings.Contains(name, "\\") {
			return errors.New("UPGRADE_ARCHIVE_INVALID")
		}
		to := filepath.Join(destination, filepath.FromSlash(name))
		switch h.Typeflag {
		case tar.TypeDir:
			e = os.MkdirAll(to, 0755)
		case tar.TypeReg, tar.TypeRegA:
			if h.Size < 0 || h.Size > 4<<30 || total+h.Size > 12<<30 {
				return errors.New("UPGRADE_ARCHIVE_TOO_LARGE")
			}
			total += h.Size
			if e = os.MkdirAll(filepath.Dir(to), 0755); e != nil {
				return e
			}
			var out *os.File
			out, e = os.OpenFile(to, os.O_CREATE|os.O_EXCL|os.O_WRONLY, os.FileMode(h.Mode)&0755)
			if e == nil {
				_, e = io.Copy(out, archive)
				e = errors.Join(e, out.Close())
			}
		case tar.TypeSymlink, tar.TypeLink:
			if e = os.MkdirAll(filepath.Dir(to), 0755); e != nil {
				return e
			}
			var target string
			if h.Typeflag == tar.TypeLink {
				target = path.Clean(h.Linkname)
				if !strings.HasPrefix(target, "payload/") {
					return errors.New("UPGRADE_ARCHIVE_INVALID")
				}
				target = strings.TrimPrefix(target, "payload/")
			} else {
				if path.IsAbs(h.Linkname) || strings.Contains(h.Linkname, "\\") {
					return errors.New("UPGRADE_ARCHIVE_INVALID")
				}
				target = path.Clean(path.Join(path.Dir(name), h.Linkname))
			}
			if !filepath.IsLocal(filepath.FromSlash(target)) {
				return errors.New("UPGRADE_ARCHIVE_INVALID")
			}
			links = append(links, link{name, target, h.Typeflag == tar.TypeLink})
		default:
			return errors.New("UPGRADE_ARCHIVE_INVALID")
		}
		if e != nil {
			return e
		}
	}
	// Links are made last, after all regular files, so archive order cannot
	// redirect a later file outside this new private program slot.
	for _, l := range links {
		from := filepath.Join(destination, filepath.FromSlash(l.name))
		to := filepath.Join(destination, filepath.FromSlash(l.target))
		if l.hard {
			info, e := os.Lstat(to)
			if e != nil || !info.Mode().IsRegular() {
				return errors.New("UPGRADE_ARCHIVE_INVALID")
			}
			e = os.Link(to, from)
		} else {
			relative, _ := filepath.Rel(filepath.Dir(from), to)
			e = os.Symlink(relative, from)
		}
		if e != nil {
			return e
		}
	}
	for _, l := range links {
		resolved, e := filepath.EvalSymlinks(filepath.Join(destination, filepath.FromSlash(l.name)))
		if e != nil {
			return e
		}
		relative, e := filepath.Rel(destination, resolved)
		if e != nil || !filepath.IsLocal(relative) {
			return errors.New("UPGRADE_ARCHIVE_INVALID")
		}
	}
	return nil
}
