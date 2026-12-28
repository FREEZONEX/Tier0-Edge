package nativeupgrade

import (
	"backend/internal/fleetprotocol"
	"backend/internal/infra/privatefs"
	"backend/internal/nativedesktop"
	"backend/internal/product"
	"backend/internal/runtimeenv"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ReleasePolicyPublicKey is the compiled trust anchor for recovering journals
// created by launchers that used signed release policies.
var ReleasePolicyPublicKey string

const PolicySigningDomain = "tier0-native-upgrade-policy-v1\n"

type Compatibility struct {
	Format        int    `json:"format"`
	PostgresMajor string `json:"postgresMajor"`
	Metadata      string `json:"metadata"`
	Data          string `json:"data"`
}

type ApprovedRelease struct {
	Version        string `json:"version"`
	Revision       uint32 `json:"revision"`
	SourceRevision string `json:"sourceRevision"`
	ManifestDigest string `json:"manifestDigest"`
	Digest         string `json:"digest,omitempty"`
	Size           int64  `json:"size,omitempty"`
	// Windows Setup records the previous program tree before a local upgrade.
	ProgramInventoryDigest string `json:"programInventoryDigest,omitempty"`
}

// ApprovedPair records the exact installed and target program for one
// transaction. Older signed policies also store this representation.
type ApprovedPair struct {
	From              ApprovedRelease `json:"from"`
	To                ApprovedRelease `json:"to"`
	ProgramOnly       bool            `json:"programOnly"`
	DataCompatibility Compatibility   `json:"dataCompatibility"`
}

type ReleasePolicy struct {
	SchemaVersion int            `json:"schemaVersion"`
	SiteProfile   string         `json:"siteProfile"`
	Platform      string         `json:"platform"`
	IssuedAt      int64          `json:"issuedAt"`
	ExpiresAt     int64          `json:"expiresAt"`
	Pairs         []ApprovedPair `json:"pairs"`
}

type SignedReleasePolicy struct {
	Payload   json.RawMessage `json:"payload"`
	Signature string          `json:"signature"`
}

// PreservedJSON serializes as base64 in journals so MarshalIndent cannot change
// signature or manifest bytes. Historical embedded JSON objects remain readable.
type PreservedJSON []byte

func (value PreservedJSON) MarshalJSON() ([]byte, error) { return json.Marshal([]byte(value)) }
func (value *PreservedJSON) UnmarshalJSON(raw []byte) error {
	if len(raw) > 0 && raw[0] == '{' {
		// Historical MarshalIndent journals reformatted the compact payload
		// emitted by our signer. Restore that representation only on this old
		// storage path; VerifyReleasePolicy still requires a valid exact signature.
		var compact bytes.Buffer
		if json.Compact(&compact, raw) != nil {
			return errors.New("UPGRADE_POLICY_INVALID")
		}
		*value = append((*value)[:0], compact.Bytes()...)
		return nil
	}
	var decoded []byte
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return err
	}
	*value = decoded
	return nil
}

type installedRelease struct {
	Distribution   runtimeenv.Distribution `json:"distribution"`
	ProductVersion string                  `json:"productVersion"`
	Revision       uint32                  `json:"revision"`
	SourceRevision string                  `json:"sourceRevision"`
	SiteProfile    string                  `json:"siteProfile"`
	Files          map[string]string       `json:"files"`
}

type PreparedUpgrade struct {
	Current             fleetprotocol.UpgradeVersion `json:"current"`
	Target              fleetprotocol.UpgradeVersion `json:"target"`
	PackageFile         string                       `json:"packageFile"`
	Release             Release                      `json:"release"`
	Pair                ApprovedPair                 `json:"pair"`
	SignedPolicy        PreservedJSON                `json:"signedPolicy"`
	SiteProfile         string                       `json:"siteProfile"`
	SiteConfig          *nativedesktop.SiteProfile   `json:"siteConfig,omitempty"`
	PreviousSiteProfile string                       `json:"previousSiteProfile,omitempty"`
	TargetManifest      PreservedJSON                `json:"targetManifest,omitempty"`
	packageVerified     bool
}

func upgradeError(code string) error { return errors.New(code) }

func validSHA(value string) bool {
	return len(value) == 64 && strings.Trim(value, "0123456789abcdef") == ""
}

func manifestAt(programRoot string) (installedRelease, []byte, error) {
	var installed installedRelease
	if !filepath.IsAbs(programRoot) || filepath.Clean(programRoot) != programRoot {
		return installed, nil, upgradeError("UPGRADE_INSTALLATION_INVALID")
	}
	path := filepath.Join(programRoot, "package.json")
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 2<<20 {
		return installed, nil, upgradeError("UPGRADE_INSTALLATION_INVALID")
	}
	raw, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(raw, &installed) != nil {
		return installed, nil, upgradeError("UPGRADE_INSTALLATION_INVALID")
	}
	if installed.SiteProfile == "" {
		installed.SiteProfile = nativedesktop.LegacySiteProfile
	}
	if !nativedesktop.KnownSite(installed.SiteProfile) {
		return installed, nil, upgradeError("UPGRADE_SITE_INVALID")
	}
	// An old installation may predate package-specific configuration.
	if _, err := nativedesktop.SiteFromManifest(raw); err != nil {
		var legacy struct {
			SiteConfig json.RawMessage `json:"siteConfig"`
		}
		if json.Unmarshal(raw, &legacy) != nil || len(legacy.SiteConfig) != 0 {
			return installed, nil, upgradeError("UPGRADE_SITE_INVALID")
		}
	}
	return installed, raw, nil
}

func digestBytes(raw []byte) string { sum := sha256.Sum256(raw); return hex.EncodeToString(sum[:]) }

func policyAsset(platform string) string {
	return map[string]string{"windows/amd64": "Tier0-Edge-Windows-x64-Setup.exe", "darwin/arm64": "Tier0-Edge-macOS-arm64.dmg", "darwin/amd64": "Tier0-Edge-macOS-amd64.dmg", "linux/amd64": "Tier0-Edge-linux-amd64.run", "linux/arm64": "Tier0-Edge-linux-arm64.run"}[platform]
}

// VerifyReleasePolicy verifies the exact payload bytes. The signature does not
// depend on JSON reserialization or map iteration order.
func VerifyReleasePolicy(raw []byte, public, site, platform string, now time.Time) (ReleasePolicy, error) {
	var envelope SignedReleasePolicy
	var policy ReleasePolicy
	key, err := base64.RawURLEncoding.DecodeString(public)
	if err != nil || len(key) != ed25519.PublicKeySize {
		return policy, upgradeError("UPGRADE_POLICY_KEY_UNAVAILABLE")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&envelope) != nil || decoder.Decode(new(any)) != io.EOF || len(envelope.Payload) == 0 {
		return policy, upgradeError("UPGRADE_POLICY_INVALID")
	}
	signature, err := base64.RawURLEncoding.DecodeString(envelope.Signature)
	if err != nil || !ed25519.Verify(key, append([]byte(PolicySigningDomain), envelope.Payload...), signature) {
		return policy, upgradeError("UPGRADE_POLICY_SIGNATURE_INVALID")
	}
	decoder = json.NewDecoder(bytes.NewReader(envelope.Payload))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&policy) != nil || decoder.Decode(new(any)) != io.EOF || policy.SchemaVersion != 1 || policy.SiteProfile != site || policy.Platform != platform || len(policy.Pairs) > 256 || policy.IssuedAt > now.UnixMilli()+30000 || policy.ExpiresAt <= now.UnixMilli() || policy.ExpiresAt <= policy.IssuedAt || policy.ExpiresAt-policy.IssuedAt > int64((30*24*time.Hour)/time.Millisecond) {
		return policy, upgradeError("UPGRADE_POLICY_INVALID")
	}
	return policy, nil
}

// CheckAt is a read-only check against the installation and its release source.
func CheckAt(ctx context.Context, programRoot string) (fleetprotocol.UpgradeCheck, error) {
	view, _, err := resolveApproved(ctx, programRoot)
	if err != nil {
		view.Eligible = false
		view.Reason = err.Error()
	}
	return view, nil
}

func resolveApproved(ctx context.Context, programRoot string) (fleetprotocol.UpgradeCheck, *PreparedUpgrade, error) {
	return resolveApprovedMode(ctx, programRoot, false, "")
}

func resolveApprovedMode(ctx context.Context, programRoot string, localInstaller bool, installerSite string) (fleetprotocol.UpgradeCheck, *PreparedUpgrade, error) {
	var view fleetprotocol.UpgradeCheck
	installed, raw, err := manifestAt(programRoot)
	if err != nil {
		return view, nil, err
	}
	view.Current = fleetprotocol.UpgradeVersion{Version: installed.ProductVersion, Revision: installed.Revision}
	id := runtimeenv.Identity()
	if id.Edition != "edge" || id.Deployment != "native" || installed.Distribution.Identity != id || installed.Distribution.ProductVersion != installed.ProductVersion || installed.Distribution.CodeVersion != installed.SourceRevision || runtimeenv.BuildRevision == "dev" {
		return view, nil, upgradeError("UPGRADE_RELEASE_IDENTITY_UNAVAILABLE")
	}
	if !localInstaller && (installed.ProductVersion != runtimeenv.BuildVersion || installed.SourceRevision != runtimeenv.BuildRevision) {
		return view, nil, upgradeError("UPGRADE_RELEASE_IDENTITY_UNAVAILABLE")
	}
	site := installed.SiteProfile
	if installerSite != "" {
		site = installerSite
	}
	profile, ok := nativedesktop.LookupSiteProfile(site)
	if !ok {
		return view, nil, upgradeError("UPGRADE_SITE_INVALID")
	}
	asset := policyAsset(id.Platform)
	if asset == "" {
		return view, nil, upgradeError("UPGRADE_PLATFORM_UNSUPPORTED")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	release, err := latestRelease(ctx, profile, asset, installed.ProductVersion, installed.Revision, site != installed.SiteProfile)
	if err != nil {
		return view, nil, upgradeError("UPGRADE_RELEASE_UNAVAILABLE")
	}
	if release == nil {
		return view, nil, upgradeError("UPGRADE_NO_UPDATE")
	}
	view.Target = &fleetprotocol.UpgradeVersion{Version: release.Version, Revision: release.Revision, Digest: release.Digest}
	prepared, err := prepareOfficialRelease(programRoot, installed, raw, *release, site, localInstaller)
	view.Eligible = err == nil
	return view, prepared, err
}

// PrepareAt re-resolves release eligibility immediately before downloading. Native
// adapters own EXE/DMG/RUN extraction, then must ValidatePreparedPayload before
// stopping anything. No data-directory argument or mutation occurs here.
func PrepareAt(ctx context.Context, programRoot string, target fleetprotocol.UpgradeStartRequest, staging string, report func(DownloadProgress)) (*PreparedUpgrade, error) {
	_, prepared, err := resolveApproved(ctx, programRoot)
	return downloadPrepared(ctx, programRoot, target, staging, prepared, err, report)
}

// PrepareWindowsSetupUpgradeAt verifies the running Setup against the official
// release before the installer can stage a replacement for the original tree.
// The interactive installer may supply its own site when switching an instance.
func PrepareWindowsSetupUpgradeAt(ctx context.Context, programRoot string, target fleetprotocol.UpgradeStartRequest, packageFile, installerSite string) (*PreparedUpgrade, error) {
	if runtimeenv.Identity().Platform != "windows/amd64" {
		return nil, upgradeError("UPGRADE_BOOTSTRAP_LAYOUT_UNSUPPORTED")
	}
	prepared, err := resolveLocalInstaller(ctx, programRoot, target.TargetVersion, target.TargetRevision, installerSite)
	if err != nil {
		return nil, err
	}
	if target.TargetDigest != prepared.Target.Digest {
		return nil, upgradeError("UPGRADE_TARGET_CHANGED")
	}
	prepared, err = verifyInstallerPackage(ctx, prepared, packageFile)
	if err != nil {
		return nil, err
	}
	if err = requireProgramSpace(programRoot, prepared.Release.Size); err != nil {
		return nil, err
	}
	return prepared, nil
}

// PrepareDarwinInstallerUpgradeAt downloads the exact official DMG matching
// the mounted recovery installer. The installed launcher need not support it.
func PrepareDarwinInstallerUpgradeAt(ctx context.Context, programRoot, staging, version string, revision uint32, installerSite string) (*PreparedUpgrade, error) {
	if !strings.HasPrefix(runtimeenv.Identity().Platform, "darwin/") {
		return nil, upgradeError("UPGRADE_BOOTSTRAP_LAYOUT_UNSUPPORTED")
	}
	prepared, err := resolveLocalInstaller(ctx, programRoot, version, revision, installerSite)
	if err != nil {
		return nil, err
	}
	target := fleetprotocol.UpgradeStartRequest{TargetVersion: prepared.Target.Version, TargetRevision: prepared.Target.Revision, TargetDigest: prepared.Target.Digest}
	return downloadPrepared(ctx, programRoot, target, staging, prepared, nil, nil)
}

// PrepareLinuxInstallerUpgradeAt verifies the complete .run selected by the
// recovery installer before any program directory or service is changed.
func PrepareLinuxInstallerUpgradeAt(ctx context.Context, programRoot, packageFile, version string, revision uint32, installerSite string) (*PreparedUpgrade, error) {
	if !strings.HasPrefix(runtimeenv.Identity().Platform, "linux/") {
		return nil, upgradeError("UPGRADE_BOOTSTRAP_LAYOUT_UNSUPPORTED")
	}
	prepared, err := resolveLocalInstaller(ctx, programRoot, version, revision, installerSite)
	if err != nil {
		return nil, err
	}
	if err = RequireProgramSpace(programRoot, prepared.Release.Size); err != nil {
		return nil, err
	}
	return verifyInstallerPackage(ctx, prepared, packageFile)
}

func resolveLocalInstaller(ctx context.Context, programRoot, version string, revision uint32, installerSite string) (*PreparedUpgrade, error) {
	linkedSite := runtimeenv.BuildNativeSiteProfile
	if linkedSite == "" && installerSite != "" {
		linkedSite = nativedesktop.ExecutableSite()
	}
	if installerSite != "" && installerSite != linkedSite {
		return nil, upgradeError("UPGRADE_BOOTSTRAP_SITE_MISMATCH")
	}
	_, prepared, err := resolveApprovedMode(ctx, programRoot, true, installerSite)
	if err != nil {
		return nil, err
	}
	if version != prepared.Target.Version || revision != prepared.Target.Revision {
		return nil, upgradeError("UPGRADE_TARGET_CHANGED")
	}
	return prepared, nil
}

func verifyInstallerPackage(ctx context.Context, prepared *PreparedUpgrade, packageFile string) (*PreparedUpgrade, error) {
	if err := safeResolved(packageFile); err != nil {
		return nil, err
	}
	f, err := os.Open(packageFile)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() != prepared.Release.Size {
		f.Close()
		return nil, upgradeError("UPGRADE_PACKAGE_INVALID")
	}
	hash := sha256.New()
	n, readErr := io.Copy(hash, io.LimitReader(f, prepared.Release.Size+1))
	closeErr := f.Close()
	if readErr != nil || closeErr != nil || n != prepared.Release.Size || hex.EncodeToString(hash.Sum(nil)) != prepared.Target.Digest {
		return nil, upgradeError("UPGRADE_PACKAGE_INVALID")
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	prepared.PackageFile = packageFile
	prepared.packageVerified = true
	return prepared, nil
}

func downloadPrepared(ctx context.Context, programRoot string, target fleetprotocol.UpgradeStartRequest, staging string, prepared *PreparedUpgrade, err error, report func(DownloadProgress)) (*PreparedUpgrade, error) {
	if err != nil {
		return nil, err
	}
	if target.TargetVersion != prepared.Target.Version || target.TargetRevision != prepared.Target.Revision || target.TargetDigest != prepared.Target.Digest {
		return nil, upgradeError("UPGRADE_TARGET_CHANGED")
	}
	info, err := os.Lstat(staging)
	if !filepath.IsAbs(staging) || err != nil || !info.IsDir() || !privatefs.IsPrivate(staging, info) {
		return nil, upgradeError("UPGRADE_STAGING_INVALID")
	}
	if err = RequireProgramSpace(programRoot, prepared.Release.Size); err != nil {
		return nil, err
	}
	file, err := prepared.Release.download(ctx, staging, 3*time.Second, report)
	if err != nil {
		return nil, upgradeError("UPGRADE_DOWNLOAD_FAILED")
	}
	artifact, err := os.OpenFile(file, os.O_RDWR, 0)
	if err != nil {
		return nil, upgradeError("UPGRADE_DOWNLOAD_FAILED")
	}
	syncErr := artifact.Sync()
	closeErr := artifact.Close()
	if syncErr != nil || closeErr != nil {
		return nil, upgradeError("UPGRADE_DOWNLOAD_FAILED")
	}
	prepared.PackageFile = file
	prepared.packageVerified = true
	return prepared, nil
}

func ValidatePreparedPayload(prepared *PreparedUpgrade, programRoot string) error {
	if prepared == nil {
		return upgradeError("UPGRADE_POLICY_INVALID")
	}
	if err := verifyPreparedApproval(prepared); err != nil {
		return err
	}
	installed, raw, err := manifestAt(programRoot)
	if err != nil {
		return err
	}
	to := prepared.Pair.To
	if prepared.Target != (fleetprotocol.UpgradeVersion{Version: to.Version, Revision: to.Revision, Digest: to.Digest}) {
		return upgradeError("UPGRADE_TARGET_CHANGED")
	}
	manifestDigest := digestBytes(raw)
	pinManifest := len(prepared.SignedPolicy) == 0 && to.ManifestDigest == "" && prepared.packageVerified
	if (!pinManifest && manifestDigest != to.ManifestDigest) || installed.ProductVersion != to.Version || installed.Revision != to.Revision || installed.SourceRevision != to.SourceRevision || installed.Distribution.ProductVersion != to.Version || installed.Distribution.CodeVersion != to.SourceRevision || installed.Distribution.Identity != (product.Identity{Edition: "edge", Deployment: "native", Platform: runtimeenv.Identity().Platform}) || installed.SiteProfile != prepared.SiteProfile || Compatibility(installed.Distribution.DataCompatibility) != prepared.Pair.DataCompatibility || !prepared.Pair.ProgramOnly || len(installed.Files) == 0 {
		return upgradeError("UPGRADE_PAYLOAD_INVALID")
	}
	if err := verifyManifestFiles(programRoot, installed.Files); err != nil {
		return err
	}
	if pinManifest {
		prepared.Pair.To.ManifestDigest = manifestDigest
	}
	return nil
}
