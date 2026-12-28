package nativeupgrade

import (
	"backend/internal/fleetprotocol"
	"backend/internal/nativedesktop"
	"backend/internal/runtimeenv"
	"fmt"
	"strings"
	"time"
)

// The fixed release catalog identifies the target. The launcher checks the
// installed package and validates the target program before replacing it.
func prepareOfficialRelease(programRoot string, installed installedRelease, installedManifest []byte, release Release, site string, localInstaller bool) (*PreparedUpgrade, error) {
	current := fleetprotocol.UpgradeVersion{Version: installed.ProductVersion, Revision: installed.Revision}
	target := fleetprotocol.UpgradeVersion{Version: release.Version, Revision: release.Revision, Digest: release.Digest}
	prepared := &PreparedUpgrade{
		Current: current, Target: target, Release: release, SiteProfile: site,
		Pair: ApprovedPair{
			From:        ApprovedRelease{Version: current.Version, Revision: current.Revision, SourceRevision: installed.SourceRevision, ManifestDigest: digestBytes(installedManifest)},
			To:          ApprovedRelease{Version: target.Version, Revision: target.Revision, SourceRevision: release.SourceRevision, Digest: target.Digest, Size: release.Size},
			ProgramOnly: true, DataCompatibility: Compatibility(installed.Distribution.DataCompatibility),
		},
	}
	if profile, ok := nativedesktop.LookupSiteProfile(site); ok {
		prepared.SiteConfig = &profile
	}
	if site != installed.SiteProfile {
		prepared.PreviousSiteProfile = installed.SiteProfile
	}
	if err := verifyOfficialApproval(prepared); err != nil {
		return nil, err
	}
	if localInstaller && (release.SourceRevision != runtimeenv.BuildRevision || release.Version != runtimeenv.BuildVersion) {
		return nil, upgradeError("UPGRADE_TARGET_CHANGED")
	}
	if localInstaller && runtimeenv.Identity().Platform == "windows/amd64" {
		if len(installed.Files) != 0 {
			if err := CheckProgramInventory(programRoot); err != nil {
				return nil, err
			}
		}
		// Capture the exact previous program before any stop or replacement.
		// Earlier Windows packages only carried a size-based file list.
		fingerprint, err := programFingerprint(programRoot, installed.Files)
		if err != nil {
			return nil, err
		}
		prepared.Pair.From.ProgramInventoryDigest = fingerprint
	}
	return prepared, nil
}

func verifyOfficialApproval(prepared *PreparedUpgrade) error {
	release, pair := prepared.Release, prepared.Pair
	platform := runtimeenv.Identity().Platform
	profile, ok := nativedesktop.ResolveSite(prepared.SiteProfile, prepared.SiteConfig)
	if !ok || release.Source != profile.UpdatePath || release.Asset != policyAsset(platform) || release.Asset == "" ||
		release.URL != fmt.Sprintf("%s%s/v%s-revision-%d-%s", ossPrefix, profile.UpdatePath, release.Version, release.Revision, release.Asset) ||
		release.Size <= 0 || release.Size > maxPackageSize || !validSHA(release.Digest) ||
		len(release.SourceRevision) != 40 || strings.Trim(release.SourceRevision, "0123456789abcdef") != "" {
		return upgradeError("UPGRADE_RELEASE_UNAVAILABLE")
	}
	siteSwitch := prepared.PreviousSiteProfile != ""
	if siteSwitch {
		previousKnown := nativedesktop.KnownSite(prepared.PreviousSiteProfile)
		if !previousKnown || prepared.PreviousSiteProfile == prepared.SiteProfile {
			return upgradeError("UPGRADE_SITE_INVALID")
		}
	}
	toFrom, toErr := runtimeenv.CompareNativeVersions(release.Version, release.Revision, pair.From.Version, pair.From.Revision)
	sameBuildSwitch := siteSwitch && release.SourceRevision == pair.From.SourceRevision
	if toErr != nil || toFrom < 0 || (toFrom == 0 && !sameBuildSwitch) || !validSHA(pair.From.ManifestDigest) ||
		len(pair.From.SourceRevision) != 40 || strings.Trim(pair.From.SourceRevision, "0123456789abcdef") != "" ||
		pair.From.Version != prepared.Current.Version || pair.From.Revision != prepared.Current.Revision ||
		pair.To.Version != release.Version || pair.To.Revision != release.Revision || pair.To.SourceRevision != release.SourceRevision ||
		pair.To.Digest != release.Digest || pair.To.Size != release.Size ||
		prepared.Target != (fleetprotocol.UpgradeVersion{Version: release.Version, Revision: release.Revision, Digest: release.Digest}) {
		return upgradeError("UPGRADE_PAIR_NOT_APPROVED")
	}
	contract := pair.DataCompatibility
	if !pair.ProgramOnly || contract.Format != 1 || contract.PostgresMajor != "17" || contract.Metadata == "" || contract.Data == "" {
		return upgradeError("UPGRADE_DATA_CONTRACT_UNSUPPORTED")
	}
	return nil
}

func verifyPreparedApproval(prepared *PreparedUpgrade) error {
	if len(prepared.SignedPolicy) == 0 {
		return verifyOfficialApproval(prepared)
	}
	policy, err := VerifyReleasePolicy(prepared.SignedPolicy, ReleasePolicyPublicKey, prepared.SiteProfile, runtimeenv.Identity().Platform, time.Now())
	if err != nil {
		return err
	}
	for _, pair := range policy.Pairs {
		if pair == prepared.Pair {
			return nil
		}
	}
	return upgradeError("UPGRADE_PAIR_NOT_APPROVED")
}
