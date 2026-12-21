package main

import (
	"backend/internal/fleetprotocol"
	"backend/internal/nativedesktop"
	"backend/internal/nativeui"
	"backend/internal/nativeupgrade"
	"backend/internal/runtimeenv"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"golang.org/x/sys/unix"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func otherLinuxPlatform() string {
	if runtime.GOARCH == "arm64" {
		return "linux/amd64"
	}
	return "linux/arm64"
}

// Program transaction regressions use actual filesystem renames and signed
// fixture metadata; no PostgreSQL, Fleet connection or shared service is used.
func TestNativeProgramUpgradeRecovery(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("desktop/service ledger is restored by the non-root owner")
	}
	oldMode, oldKey := runtimeenv.BuildDeployment, nativeupgrade.ReleasePolicyPublicKey
	runtimeenv.BuildDeployment = "native"
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	nativeupgrade.ReleasePolicyPublicKey = base64.RawURLEncoding.EncodeToString(public)
	t.Cleanup(func() {
		runtimeenv.BuildDeployment, nativeupgrade.ReleasePolicyPublicKey = oldMode, oldKey
	})
	for _, interruption := range []string{"normalRollback", "atomicSwitchGap", "twoRenameGap", "rollbackExchangeGap", "successfulRetention", "tamperedPayload"} {
		t.Run(interruption, func(t *testing.T) {
			base := t.TempDir()
			root, program := filepath.Join(base, "instance"), filepath.Join(base, "program")
			for _, dir := range []string{root, filepath.Join(root, "state"), filepath.Join(root, "data"), filepath.Join(root, "fleet"), program} {
				if err = os.MkdirAll(dir, 0700); err != nil {
					t.Fatal(err)
				}
			}
			protected := map[string]string{"data/rows": "business data", "fleet/identity": "original enrolled identity", "state/environment.json": "original settings"}
			for rel, value := range protected {
				if err = os.WriteFile(filepath.Join(root, rel), []byte(value), 0600); err != nil {
					t.Fatal(err)
				}
			}
			oldLedger := []byte(`{"productVersion":"3.0.0","revision":7,"sourceRevision":"old"}`)
			if err = os.WriteFile(filepath.Join(root, "state", "install-state.json"), oldLedger, 0600); err != nil {
				t.Fatal(err)
			}
			writeManifest := func(destination, source string, revision uint32) []byte {
				if e := os.MkdirAll(destination, 0700); e != nil {
					t.Fatal(e)
				}
				content := []byte("program-" + source)
				sum := sha256.Sum256(content)
				if e := os.WriteFile(filepath.Join(destination, "program.bin"), content, 0700); e != nil {
					t.Fatal(e)
				}
				manifest := map[string]any{"productVersion": "3.0.0", "revision": revision, "sourceRevision": source, "siteProfile": "ali-prod", "files": map[string]string{"program.bin": hex.EncodeToString(sum[:])}, "distribution": map[string]any{"edition": "edge", "deployment": "native", "platform": runtimeenv.Identity().Platform, "productVersion": "3.0.0", "codeVersion": source, "dataCompatibility": nativeupgrade.Compatibility{Format: 1, PostgresMajor: "17", Metadata: "metadata/1", Data: "data/3"}}}
				raw, e := json.Marshal(manifest)
				if e != nil {
					t.Fatal(e)
				}
				if e = os.WriteFile(filepath.Join(destination, "package.json"), raw, 0600); e != nil {
					t.Fatal(e)
				}
				return raw
			}
			digest := func(raw []byte) string { sum := sha256.Sum256(raw); return hex.EncodeToString(sum[:]) }
			oldManifest := writeManifest(program, "old", 7)
			prepare := func(operation, fromSource, toSource string, from, to uint32, previous []byte) (*nativeupgrade.Transaction, []byte) {
				request := fleetprotocol.UpgradeStartRequest{OperationID: operation, TargetVersion: "3.0.0", TargetRevision: to, TargetDigest: strings.Repeat("a", 64)}
				current, target := fleetprotocol.UpgradeVersion{Version: "3.0.0", Revision: from}, fleetprotocol.UpgradeVersion{Version: "3.0.0", Revision: to, Digest: request.TargetDigest}
				tx, e := nativeupgrade.NewTransaction(root, program, request, current, target)
				if e != nil {
					t.Fatal(e)
				}
				next := writeManifest(tx.StageDir(), toSource, to)
				pair := nativeupgrade.ApprovedPair{From: nativeupgrade.ApprovedRelease{Version: "3.0.0", Revision: from, SourceRevision: fromSource, ManifestDigest: digest(previous)}, To: nativeupgrade.ApprovedRelease{Version: "3.0.0", Revision: to, SourceRevision: toSource, ManifestDigest: digest(next), Digest: request.TargetDigest, Size: 100}, ProgramOnly: true, DataCompatibility: nativeupgrade.Compatibility{Format: 1, PostgresMajor: "17", Metadata: "metadata/1", Data: "data/3"}}
				payload, e := json.Marshal(nativeupgrade.ReleasePolicy{SchemaVersion: 1, SiteProfile: "ali-prod", Platform: runtimeenv.Identity().Platform, IssuedAt: time.Now().Add(-time.Minute).UnixMilli(), ExpiresAt: time.Now().Add(time.Hour).UnixMilli(), Pairs: []nativeupgrade.ApprovedPair{pair}})
				if e != nil {
					t.Fatal(e)
				}
				signed, e := json.Marshal(nativeupgrade.SignedReleasePolicy{Payload: payload, Signature: base64.RawURLEncoding.EncodeToString(ed25519.Sign(private, append([]byte(nativeupgrade.PolicySigningDomain), payload...)))})
				if e != nil {
					t.Fatal(e)
				}
				if e = tx.BindPrepared(&nativeupgrade.PreparedUpgrade{Current: current, Target: target, Pair: pair, SignedPolicy: signed, SiteProfile: "ali-prod"}); e != nil {
					t.Fatal(e)
				}
				return tx, next
			}
			tx, newManifest := prepare("first", "old", "new", 7, 8, oldManifest)
			switch interruption {
			case "tamperedPayload":
				if e := os.WriteFile(filepath.Join(tx.StageDir(), "program.bin"), []byte("tampered"), 0700); e != nil {
					t.Fatal(e)
				}
				if e := tx.Switch(); e == nil {
					t.Fatal("tampered candidate accepted")
				}
				if !tx.MatchesPreviousProgram(program) {
					t.Fatal("preflight failure switched original program")
				}
				return
			case "atomicSwitchGap":
				if e := tx.SetPhase("running", "switching", ""); e != nil {
					t.Fatal(e)
				}
				if e := unix.Renameat2(unix.AT_FDCWD, program, unix.AT_FDCWD, tx.StageDir(), unix.RENAME_EXCHANGE); e != nil {
					t.Fatal(e)
				}
			case "twoRenameGap":
				if e := tx.SetPhase("running", "oldMoved", ""); e != nil {
					t.Fatal(e)
				}
				if e := os.Rename(program, tx.PreviousDir()); e != nil {
					t.Fatal(e)
				}
			default:
				if e := tx.Switch(); e != nil {
					t.Fatal(e)
				}
			}
			if interruption == "successfulRetention" {
				if e := tx.Commit(); e != nil {
					t.Fatal(e)
				}
				if tx.Operation().ObservedVersion == nil || *tx.Operation().ObservedVersion != *tx.Operation().Target {
					t.Fatal("commit did not prove exact version tuple")
				}
				next, _ := prepare("second", "new", "third", 8, 9, newManifest)
				if e := next.Switch(); e != nil {
					t.Fatal(e)
				}
				raw, e := os.ReadFile(filepath.Join(next.PreviousDir(), "program.bin"))
				if e != nil || string(raw) != "program-new" {
					t.Fatalf("only immediate prior program must remain: %s %v", raw, e)
				}
				if e = next.Rollback("UPGRADE_FIXTURE"); e != nil {
					t.Fatal(e)
				}
				if next.Operation().State != "running" || next.Operation().Phase != "rollbackVerifying" {
					t.Fatal("rollback prematurely terminal")
				}
				return
			}
			if interruption == "rollbackExchangeGap" {
				if e := tx.SetPhase("running", "rollingBack", "UPGRADE_FIXTURE"); e != nil {
					t.Fatal(e)
				}
				if e := unix.Renameat2(unix.AT_FDCWD, program, unix.AT_FDCWD, tx.PreviousDir(), unix.RENAME_EXCHANGE); e != nil {
					t.Fatal(e)
				}
			} else if interruption == "normalRollback" {
				if e := os.WriteFile(filepath.Join(root, "state", "install-state.json"), []byte(`{"revision":8}`), 0600); e != nil {
					t.Fatal(e)
				}
				if e := tx.Rollback("UPGRADE_FIXTURE"); e != nil {
					t.Fatal(e)
				}
			}
			loaded, e := nativeupgrade.ReadTransaction(root)
			if e != nil {
				t.Fatal(e)
			}
			if e = loaded.Recover(); e != nil {
				t.Fatal(e)
			}
			if !loaded.MatchesPreviousProgram(program) {
				t.Fatal("recovery did not retain old program")
			}
			if loaded.Operation().State != "running" || loaded.Operation().Phase != "rollbackVerifying" {
				t.Fatalf("old program has not yet passed readiness: %+v", loaded.Operation())
			}
			if e = loaded.ConfirmRollback(); e != nil {
				t.Fatal(e)
			}
			if loaded.Operation().State != "rolledBack" {
				t.Fatal("healthy rollback did not become terminal")
			}
			for rel, value := range protected {
				raw, e := os.ReadFile(filepath.Join(root, rel))
				if e != nil || string(raw) != value {
					t.Fatalf("data/identity changed: %s %v", rel, e)
				}
			}
			raw, e := os.ReadFile(filepath.Join(root, "state", "install-state.json"))
			if e != nil || string(raw) != string(oldLedger) {
				t.Fatalf("old install ledger not restored: %s %v", raw, e)
			}
			if _, e = nativeupgrade.ReadOperation(root, loaded.Request); e != nil {
				t.Fatal(e)
			}
		})
	}
}

func TestNativeManagementSurvivesBusinessStartupFailure(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("native launcher runs as the installing non-root user")
	}
	oldVersion, oldMode, oldOffset := runtimeenv.BuildVersion, runtimeenv.BuildDeployment, servicePortOffset
	runtimeenv.BuildVersion, runtimeenv.BuildDeployment = "3.0.0", "native"
	t.Cleanup(func() {
		runtimeenv.BuildVersion, runtimeenv.BuildDeployment, servicePortOffset = oldVersion, oldMode, oldOffset
	})
	for _, pending := range []bool{false, true} {
		t.Run(fmt.Sprintf("pending=%t", pending), func(t *testing.T) {
			servicePortOffset = availableNativePortOffset(t)
			root, program := t.TempDir(), t.TempDir()
			for _, dir := range []string{"state", "data/postgres", "state/fleet-sites/ali-prod/identity"} {
				if err := os.MkdirAll(filepath.Join(root, dir), 0700); err != nil {
					t.Fatal(err)
				}
			}
			if err := writeJSONAtomic(filepath.Join(root, "state", "ports.json"), servicePorts{Offset: servicePortOffset}); err != nil {
				t.Fatal(err)
			}
			webPort, _ := strconv.Atoi(servicePort(runtimeenv.NativeDefaultHTTPPort))
			if err := writeJSONAtomic(runtimeenv.WindowsNetworkPath(root), runtimeenv.NativeNetwork{Mode: runtimeenv.WindowsNetworkLocal, Port: webPort}); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(program, "backend"), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(program, "postgres", "bin"), 0700); err != nil {
				t.Fatal(err)
			}
			settings := map[string]string{}
			for _, key := range []string{"PGPASSWORD", "NATS_PASSWORD", "APP_CREDENTIAL_KEY", "JWT_SECRET", "ADMIN_INITIAL_PASSWORD", "TENANT_PG_ROLE_SECRET", "SOURCE_CREDENTIAL_KEY", "FLEET_AGENT_LOCAL_TOKEN", nativedesktop.SecretEnv} {
				settings[key] = "fixture-existing-secret"
			}
			original, _ := json.Marshal(settings)
			if err := os.WriteFile(filepath.Join(root, "state", "environment.json"), original, 0600); err != nil {
				t.Fatal(err)
			}
			identity := filepath.Join(root, "state", "fleet-sites", "ali-prod", "identity", "fixture-identity")
			if err := os.WriteFile(identity, []byte("retained identity"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "state", "machine-id"), []byte("00112233445566778899aabbccddeeff"), 0600); err != nil {
				t.Fatal(err)
			}
			distribution := runtimeenv.Distribution{Identity: runtimeenv.Identity(), ProductVersion: "3.0.0", CodeVersion: runtimeenv.BuildRevision}
			distribution.DataCompatibility.Format, distribution.DataCompatibility.PostgresMajor = 1, "17"
			distribution.DataCompatibility.Metadata, distribution.DataCompatibility.Data = "metadata/1", "data/3"
			release := nativeRelease{Distribution: distribution, ProductVersion: "3.0.0", PackageVersion: "3.0.0", SourceRevision: "fixture", SiteProfile: "ali-prod", PostgresMajor: "17", DataFormat: 1, CreatedAt: time.Now()}
			if err := writeJSONAtomic(filepath.Join(root, "state", "install-state.json"), nativeInstallState{nativeRelease: release}); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "data", "postgres", "PG_VERSION"), []byte("17\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if pending {
				if err := os.WriteFile(filepath.Join(root, "state", "upgrade-pending.json"), []byte("retained pending"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			starts, endpoint := filepath.Join(root, "agent-starts"), filepath.Join(root, "agent-endpoint")
			backendID, _ := json.Marshal(runtimeenv.Identity())
			files := map[string][]byte{
				"backend/backend":       []byte(fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' '%s'\n", backendID)),
				"backend/fleet-agent":   []byte(fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$$\" >> %q\nprintf '%%s\\n%%s\\n' \"$TIER0_RUNTIME_URL\" \"$TIER0_RUNTIME_TOKEN\" > %q\ntrap 'exit 0' TERM INT\nwhile :; do sleep 1; done\n", starts, endpoint)),
				"postgres/bin/postgres": []byte("#!/bin/sh\necho fixture-postgres-startup-failure >&2\nexit 7\n"),
			}
			checksums := map[string]string{}
			for name, contents := range files {
				if err := os.WriteFile(filepath.Join(program, name), contents, 0700); err != nil {
					t.Fatal(err)
				}
				sum := sha256.Sum256(contents)
				checksums[name] = hex.EncodeToString(sum[:])
			}
			if err := writeJSONAtomic(filepath.Join(program, "package.json"), struct {
				nativeRelease
				Files map[string]string `json:"files"`
			}{release, checksums}); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			finished, phases, stopped := make(chan error, 1), make(chan string, 32), make(chan struct{})
			go func() {
				defer close(stopped)
				finished <- runManagedAt(ctx, root, program, true, func(p nativeui.Progress) {
					select {
					case phases <- p.Phase:
					default:
					}
				})
			}()
			t.Cleanup(func() {
				cancel()
				select {
				case <-stopped:
				case <-time.After(5 * time.Second):
					t.Error("fixture supervisor did not stop")
				}
			})
			waitNativeFixture(t, func() bool {
				select {
				case err := <-finished:
					t.Fatalf("management exited with the business failure: %v", err)
				case phase := <-phases:
					return phase == "failed"
				default:
				}
				return false
			})
			var target []string
			waitNativeFixture(t, func() bool {
				raw, err := os.ReadFile(endpoint)
				target = strings.Split(strings.TrimSpace(string(raw)), "\n")
				return err == nil && len(target) == 2
			})
			client := &http.Client{Timeout: time.Second, Transport: &http.Transport{Proxy: nil}}
			request, _ := http.NewRequest(http.MethodPost, target[0], strings.NewReader(`{"action":"list"}`))
			request.Header.Set("Authorization", "Bearer "+target[1])
			response, err := client.Do(request)
			if err != nil {
				t.Fatal(err)
			}
			var snapshot fleetprotocol.RuntimeSnapshot
			err = json.NewDecoder(response.Body).Decode(&snapshot)
			response.Body.Close()
			if err != nil || response.StatusCode != http.StatusOK || len(snapshot.Items) != 6 {
				t.Fatalf("runtime unavailable after startup failure: %#v, %v", snapshot, err)
			}
			for _, item := range snapshot.Items {
				if item.ID == "executor" {
					t.Fatalf("on-demand executor registered as a native service: %#v", item)
				}
			}
			if !pending {
				request, _ = http.NewRequest(http.MethodPost, target[0], strings.NewReader(`{"action":"logs","resourceId":"postgres"}`))
				request.Header.Set("Authorization", "Bearer "+target[1])
				response, err = client.Do(request)
				if err != nil {
					t.Fatal(err)
				}
				var logs fleetprotocol.RuntimeLogs
				err = json.NewDecoder(response.Body).Decode(&logs)
				response.Body.Close()
				if err != nil || response.StatusCode != http.StatusOK || !strings.Contains(logs.Text, "fixture-postgres-startup-failure") {
					t.Fatalf("startup diagnostics unavailable: %#v, %v", logs, err)
				}
			}
			first, err := os.ReadFile(starts)
			if err != nil {
				t.Fatal(err)
			}
			pid, _ := strconv.Atoi(strings.TrimSpace(string(first)))
			if pid <= 1 {
				t.Fatalf("invalid fixture agent PID: %d", pid)
			}
			if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil {
				t.Fatal(err)
			}
			waitNativeFixture(t, func() bool {
				raw, _ := os.ReadFile(starts)
				return len(strings.Fields(string(raw))) >= 2
			})
			if got, err := os.ReadFile(filepath.Join(root, "state", "environment.json")); err != nil || string(got) != string(original) {
				t.Fatalf("existing private settings changed: %v", err)
			}
			if got, err := os.ReadFile(identity); err != nil || string(got) != "retained identity" {
				t.Fatalf("existing Fleet identity changed: %v", err)
			}
			cancel()
			select {
			case err := <-finished:
				if err != nil {
					t.Fatalf("explicit shutdown failed: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("explicit shutdown did not finish")
			}
			if pending {
				if got, err := os.ReadFile(filepath.Join(root, "state", "upgrade-pending.json")); err != nil || string(got) != "retained pending" {
					t.Fatalf("pending upgrade guard changed: %v", err)
				}
			}
		})
	}
}

func waitNativeFixture(t *testing.T, ready func() bool) {
	t.Helper()
	for deadline := time.Now().Add(12 * time.Second); time.Now().Before(deadline); {
		if ready() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("native lifecycle fixture did not reach the expected state")
}

func TestNativeBackendHealthRequiresSupervisedDatabase(t *testing.T) {
	oldOffset := servicePortOffset
	servicePortOffset = availableNativePortOffset(t)
	t.Cleanup(func() { servicePortOffset = oldOffset })
	postgres, err := net.Listen("tcp", "127.0.0.1:"+servicePort("15432"))
	if err != nil {
		t.Fatal(err)
	}
	defer postgres.Close()
	nats, err := net.Listen("tcp", "127.0.0.1:"+servicePort("14222"))
	if err != nil {
		t.Fatal(err)
	}
	defer nats.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	defer server.Close()
	s := &supervisor{env: []string{"NATIVE_BACKEND_URL=" + server.URL}, services: map[string]*managedService{
		"backend":  {item: fleetprotocol.RuntimeItem{ID: "backend", State: "running"}},
		"postgres": {item: fleetprotocol.RuntimeItem{ID: "postgres", State: "running"}},
		"nats":     {item: fleetprotocol.RuntimeItem{ID: "nats", State: "running"}},
		"fleet":    {item: fleetprotocol.RuntimeItem{ID: "fleet", State: "running"}},
	}}
	snapshot, err := s.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range snapshot.Items {
		if item.ID == "backend" && item.Health != "ready" {
			t.Fatalf("healthy supervised dependencies were not ready: %#v", item)
		}
	}
	postgres.Close()
	snapshot, err = s.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range snapshot.Items {
		if item.ID == "backend" && item.Health != "unavailable" {
			t.Fatalf("HTTP 200 hid the failed PostgreSQL dependency: %#v", item)
		}
	}
}

func TestLauncherRejectsForeignArchitectureBeforeStateChanges(t *testing.T) {
	program, data := t.TempDir(), t.TempDir()
	id := runtimeenv.Identity()
	id.Platform = otherLinuxPlatform()
	manifest, err := json.Marshal(map[string]any{"distribution": runtimeenv.Distribution{Identity: id}})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(program, "package.json"), manifest, 0600); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(data, "customer-data")
	if err = os.WriteFile(sentinel, []byte("retain"), 0600); err != nil {
		t.Fatal(err)
	}
	err = runManagedAt(context.Background(), data, program, true, nil)
	if err == nil || !strings.Contains(err.Error(), "package identity does not match compiled product") {
		t.Fatalf("foreign architecture reached runtime initialization: %v", err)
	}
	entries, err := os.ReadDir(data)
	if err != nil || len(entries) != 1 || entries[0].Name() != "customer-data" {
		t.Fatalf("rejected package changed the data directory: %v, %v", entries, err)
	}
	if got, err := os.ReadFile(sentinel); err != nil || string(got) != "retain" {
		t.Fatalf("customer data changed: %q, %v", got, err)
	}
}

func TestUpgradeRejectsInstalledArchitectureChange(t *testing.T) {
	version, offset := runtimeenv.BuildVersion, servicePortOffset
	runtimeenv.BuildVersion = "3.0.0"
	t.Cleanup(func() { runtimeenv.BuildVersion, servicePortOffset = version, offset })
	servicePortOffset = availableNativePortOffset(t)
	program, data := t.TempDir(), t.TempDir()
	if err := os.Mkdir(filepath.Join(data, "state"), 0700); err != nil {
		t.Fatal(err)
	}
	release := nativeRelease{
		Distribution:   runtimeenv.Distribution{Identity: runtimeenv.Identity()},
		PackageVersion: "3.0.0-abcdef", ProductVersion: "3.0.0", SourceRevision: "test",
		PostgresMajor: "17", DataFormat: 1, CreatedAt: time.Now(),
	}
	payload := []byte("verified package fixture")
	digest := sha256.Sum256(payload)
	manifest := struct {
		nativeRelease
		Files map[string]string `json:"files"`
	}{release, map[string]string{"fixture": hex.EncodeToString(digest[:])}}
	raw, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	for name, contents := range map[string][]byte{"package.json": raw, "fixture": payload} {
		if err = os.WriteFile(filepath.Join(program, name), contents, 0600); err != nil {
			t.Fatal(err)
		}
	}
	old := nativeInstallState{nativeRelease: release}
	old.Distribution.Platform = otherLinuxPlatform()
	oldRaw, err := json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	stateFile := filepath.Join(data, "state", "install-state.json")
	if err = os.WriteFile(stateFile, oldRaw, 0600); err != nil {
		t.Fatal(err)
	}
	finish, _, err := prepareInstallation(data, program)
	if err == nil || !strings.Contains(err.Error(), "product conversion requires an explicit migration") || finish != nil {
		t.Fatalf("cross-architecture upgrade was not rejected: %v", err)
	}
	if got, err := os.ReadFile(stateFile); err != nil || string(got) != string(oldRaw) {
		t.Fatalf("installed identity changed: %q, %v", got, err)
	}
	entries, err := os.ReadDir(filepath.Join(data, "state"))
	if err != nil || len(entries) != 1 {
		t.Fatalf("rejected upgrade wrote pending state: %v, %v", entries, err)
	}
}

func TestFreshLinuxDataRootAfterPurge(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{"state", "logs", "backups/rev48", "backend", ".local/share/tailscale"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	backup := filepath.Join(root, "backups", "rev48", "backup.json")
	if err := os.WriteFile(backup, []byte("retained backup"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := validateFreshDataRoot(root); err != nil {
		t.Fatalf("purge leftovers blocked initialization: %v", err)
	}
	if got, err := os.ReadFile(backup); err != nil || string(got) != "retained backup" {
		t.Fatalf("retained backup changed: %q, %v", got, err)
	}
	if err := os.WriteFile(filepath.Join(root, "backend", "customer-data"), []byte("retain"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := validateFreshDataRoot(root); err == nil || !strings.HasSuffix(err.Error(), ": backend") {
		t.Fatalf("unrecognized backend data was accepted: %v", err)
	}
}

func availableNativePortOffset(t *testing.T) int {
	t.Helper()
	for offset := 30000; offset < 30020; offset++ {
		listeners := []net.Listener{}
		for _, raw := range nativePorts {
			port, _ := strconv.Atoi(raw)
			listener, err := net.Listen("tcp", net.JoinHostPort("0.0.0.0", strconv.Itoa(port+offset)))
			if err != nil {
				break
			}
			listeners = append(listeners, listener)
		}
		for _, listener := range listeners {
			listener.Close()
		}
		if len(listeners) == len(nativePorts) {
			return offset
		}
	}
	t.Fatal("no free native service port range")
	return 0
}

func TestNativeFleetPathsUsePackageSite(t *testing.T) {
	root := t.TempDir()
	legacy := nativedesktop.DefaultFleetPaths(root)
	if err := os.MkdirAll(legacy.Identity, 0700); err != nil {
		t.Fatal(err)
	}
	connection := filepath.Join(legacy.Identity, "connection.json")
	original := `{"centerUrl":"https://api.tier0.cn/"}`
	if err := os.WriteFile(connection, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	legacyPaths, err := nativedesktop.FleetPathsForSite(root, "ali-prod")
	if err != nil || legacyPaths != legacy {
		t.Fatalf("same-site upgrade lost the legacy binding paths: %v, %v", legacyPaths, err)
	}
	awsPaths, err := nativedesktop.FleetPathsForSite(root, "aws-prod")
	if err != nil {
		t.Fatal(err)
	}
	if awsPaths.Identity == legacy.Identity || awsPaths.Network == legacy.Network || awsPaths.Agent == legacy.Agent {
		t.Fatalf("AWS reused an Ali credential path: %v", awsPaths)
	}
	if stored, err := os.ReadFile(connection); err != nil || string(stored) != original {
		t.Fatalf("the previous site's binding changed: %v", err)
	}
	restartPaths, err := nativedesktop.FleetPathsForSite(root, "aws-prod")
	if err != nil || restartPaths != awsPaths {
		t.Fatalf("restart changed the AWS paths: %v, %v", restartPaths, err)
	}
}

func TestContainerUpgradeCheckHasNoNativeTarget(t *testing.T) {
	old := runtimeenv.BuildDeployment
	runtimeenv.BuildDeployment = "native"
	t.Cleanup(func() { runtimeenv.BuildDeployment = old })
	s := supervisor{root: t.TempDir(), programRoot: t.TempDir()}
	if err := os.WriteFile(filepath.Join(s.programRoot, "package.json"), []byte(`{"kind":"edge-container","productVersion":"3.0.1","revision":0}`), 0600); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/upgrade/check", strings.NewReader("{}"))
	var check fleetprotocol.UpgradeCheck
	if !s.serveUpgrade(w, req) || w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &check) != nil ||
		check.Eligible || check.Reason != "UPGRADE_UNSUPPORTED_INSTALLATION" || check.Current != (fleetprotocol.UpgradeVersion{}) {
		t.Fatalf("unexpected container upgrade status %d %s", w.Code, w.Body)
	}
}

func TestLegacySiteIsIndependentOfNewBuildDefault(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "package.json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if site, err := nativedesktop.PackageSiteProfile(root); err != nil || site != "ali-prod" || nativedesktop.DefaultSiteProfile != "aws-prod" {
		t.Fatalf("unexpected legacy or new site: %q, %v", site, err)
	}
}
