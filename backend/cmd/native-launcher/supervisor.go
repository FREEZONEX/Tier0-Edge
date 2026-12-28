//go:build windows || darwin || linux

// Shared native service orchestration.
package main

import (
	"backend/internal/fleetprotocol"
	"backend/internal/nativedesktop"
	"backend/internal/nativeui"
	"backend/internal/nativeupgrade"
	"backend/internal/product"
	"backend/internal/runtimeenv"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

type supervisor struct {
	installationID string
	ctx            context.Context
	root           string
	programRoot    string
	env            []string
	job            processJob
	failures       chan string
	progress       func(string, string, string)
	mu             sync.Mutex
	controlMu      sync.Mutex
	services       map[string]*managedService
	operations     map[string]fleetprotocol.RuntimeOperation
	runtimeURL     string
	runtimeToken   string
	ready          bool
	closing        bool
}

func token() string {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}
func runManagedAt(parent context.Context, root, programRoot string, noBrowser bool, observer func(nativeui.Progress)) (resultErr error) {
	if runtimeenv.IsEdge() {
		if err := recoverProgramUpgradeStartup(root, programRoot); err != nil {
			return err
		}
	}
	distribution, err := runtimeenv.ReadDistribution(programRoot)
	if err != nil {
		return err
	}
	if err = runtimeenv.ValidateDistribution(distribution); err != nil {
		return err
	}
	identityPath := root
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		identityPath = strings.ToLower(root)
	}
	sum := sha256.Sum256([]byte(identityPath))
	id := hex.EncodeToString(sum[:6])
	unlock, err := lockInstallation(root, id)
	if err != nil {
		return err
	}
	defer unlock()
	if runtimeenv.IsEdge() {
		if err := provisionDesktopUpgradeBootstrap(root, programRoot); err != nil {
			fmt.Println("Program upgrade capability unavailable:", err)
		}
	}
	persistPorts, err := loadServicePorts(root)
	if err != nil {
		return err
	}
	ctx, stopSignals := signal.NotifyContext(parent, terminationSignals()...)
	defer stopSignals()
	progress := nativeui.NewProgress()
	publish := func() {
		progress.UpdatedAt = time.Now().UnixMilli()
		_ = nativeui.WriteProgress(root, progress)
		if observer != nil {
			snapshot := progress
			snapshot.Services = append([]nativeui.ServiceProgress(nil), progress.Services...)
			observer(snapshot)
		}
	}
	defer func() {
		if resultErr != nil && ctx.Err() == nil && !errors.Is(resultErr, context.Canceled) {
			progress.Phase = "failed"
			progress.Error = resultErr.Error()
			progress.Message = supervisorMessage("启动或运行失败，请查看日志后重试", "Startup or runtime failed. Check the service logs.")
		} else {
			progress.Phase = "stopped"
			progress.Error = ""
			progress.Message = supervisorMessage("服务已停止，数据已保留", "Services stopped. Data retained.")
		}
		for i := range progress.Services {
			if progress.Services[i].State != "pending" {
				progress.Services[i].State = "stopped"
			}
		}
		publish()
	}()
	progress.Message = supervisorMessage("正在检查版本、运行实例、磁盘空间及升级备份", "Checking version, instance, disk space and upgrade backups")
	publish()
	network, commitNetwork, err := resolveNativeNetwork(parent, root)
	// 业务监听和数据预检不能阻止同一安装的管理面启动；失败仍由业务启动结果如实报告。
	businessPreflightErr := err
	autoNetwork := false
	if businessPreflightErr == nil && (runtime.GOOS == "windows" || runtime.GOOS == "darwin") {
		configured, err := hasDesktopNetworkState(root)
		if err != nil {
			businessPreflightErr = err
		}
		if err == nil && !configured {
			network, servicePortOffset, err = runtimeenv.SelectNativeInstallNetwork()
			if err != nil {
				businessPreflightErr = err
			} else {
				autoNetwork, commitNetwork = true, nil
			}
		}
	}
	if businessPreflightErr == nil {
		businessPreflightErr = checkNativeNetwork(network, servicePortOffset)
	}
	finishInstall := func() error { return nil }
	failInstall := func(error) {}
	if businessPreflightErr == nil {
		finishInstall, failInstall, businessPreflightErr = prepareInstallation(root, programRoot)
	}
	defer func() {
		if resultErr != nil && failInstall != nil {
			failInstall(resultErr)
		}
	}()
	if persistPorts != nil {
		if err := persistPorts(); err != nil {
			return fmt.Errorf("save native service ports: %w", err)
		}
	}
	progress.Message = supervisorMessage("正在检查安装文件和端口", "Checking program files and ports")
	publish()
	if _, err := os.Stat(filepath.Join(root, ".installing")); err == nil {
		return fmt.Errorf("installation is incomplete; refusing to start")
	}
	// 仅持有本安装互斥锁的监督进程消费停止请求，不触碰其他安装。
	_ = os.Remove(filepath.Join(root, "stop.request"))
	go func() {
		timer := time.NewTicker(200 * time.Millisecond)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
				if _, err := os.Stat(filepath.Join(root, "stop.request")); err == nil {
					stopSignals()
					return
				}
			}
		}
	}()
	if _, err := os.Stat(filepath.Join(programRoot, "package.json")); err != nil {
		return fmt.Errorf("package manifest missing")
	}
	for _, dir := range []string{"data", "logs", "state", "backend/etc"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0700); err != nil {
			return err
		}
	}
	if err := protectState(root); err != nil {
		return err
	}
	if autoNetwork {
		if err := writeJSONAtomic(filepath.Join(root, "state", "ports.json"), servicePorts{Offset: servicePortOffset}); err != nil {
			return fmt.Errorf("save native service ports: %w", err)
		}
		if err := writeJSONAtomic(runtimeenv.WindowsNetworkPath(root), network); err != nil {
			return fmt.Errorf("save native network: %w", err)
		}
	}
	settings := map[string]string{}
	machineFile := filepath.Join(root, "state", "machine-id")
	if _, err := os.Stat(machineFile); os.IsNotExist(err) {
		// 已登记安装沿用持久身份，不因本次宿主标识采集失败影响管理面。
		machineID, err := hostIdentity()
		if err != nil {
			return err
		}
		if err = os.WriteFile(machineFile, []byte(machineID), 0600); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	configPath := filepath.Join(root, "state", "environment.json")
	raw, err := os.ReadFile(configPath)
	if os.IsNotExist(err) {
		for _, key := range []string{"PGPASSWORD", "NATS_PASSWORD", "APP_CREDENTIAL_KEY", "JWT_SECRET", "TIER0_API_KEY", "SOURCE_CREDENTIAL_KEY", "VIDEO_CREDENTIAL_KEY", "AI_GATEWAY_CREDENTIAL_KEY", "TENANT_PG_ROLE_SECRET", "MQTT_BACKEND_PASSWORD", "EMQX_API_SECRET", "FLEET_AGENT_LOCAL_TOKEN"} {
			settings[key] = token()
		}
		for _, key := range []string{"SOURCE_CREDENTIAL_KEY", "VIDEO_CREDENTIAL_KEY", "AI_GATEWAY_CREDENTIAL_KEY"} {
			b := make([]byte, 32)
			if _, err := rand.Read(b); err != nil {
				return err
			}
			settings[key] = base64.StdEncoding.EncodeToString(b)
		}
		settings["NATIVE_HTTP_PORT"] = strconv.Itoa(network.Port)
		// Only used when seeding a new administrator. Restarts preserve the stored password.
		settings["ADMIN_INITIAL_PASSWORD"] = "tier0"
		raw, _ = json.MarshalIndent(settings, "", "  ")
		if err := os.WriteFile(configPath, raw, 0600); err != nil {
			return err
		}
	} else if err != nil {
		return err
	} else if err := json.Unmarshal(raw, &settings); err != nil {
		return err
	}
	changed := false
	if runtimeenv.IsEdge() && settings[nativedesktop.SecretEnv] == "" {
		settings[nativedesktop.SecretEnv] = token()
		changed = true
	}
	for _, key := range []string{"NATS_PASSWORD", "APP_CREDENTIAL_KEY"} {
		if settings[key] == "" {
			settings[key] = token()
			if key == "NATS_PASSWORD" && settings["REDIS_PASSWORD"] != "" {
				settings[key] = settings["REDIS_PASSWORD"]
			}
			changed = true
		}
	}
	if changed {
		raw, err := json.MarshalIndent(settings, "", "  ")
		if err != nil {
			return err
		}
		if err = os.WriteFile(configPath+".tmp", raw, 0600); err != nil {
			return err
		}
		if err = os.Rename(configPath+".tmp", configPath); err != nil {
			return err
		}
	}
	if settings["FLEET_AGENT_LOCAL_TOKEN"] == "" {
		return errors.New("missing private setting FLEET_AGENT_LOCAL_TOKEN")
	}
	port := strconv.Itoa(network.Port)
	socketDir, err := os.MkdirTemp("", "t0-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(socketDir)
	env := map[string]string{}
	for k, v := range settings {
		env[k] = v
	}
	fleet := nativedesktop.DefaultFleetPaths(root)
	if runtimeenv.IsEdge() {
		site, err := nativedesktop.PackageSiteProfile(programRoot)
		if err != nil {
			return fmt.Errorf("read package site profile: %w", err)
		}
		env[nativedesktop.SiteProfileEnv] = site
		fleet, err = nativedesktop.FleetPathsForSite(root, site)
		if err != nil {
			return fmt.Errorf("select Fleet state for the package site: %w", err)
		}
	}
	if runtime.GOOS == "windows" {
		env[runtimeenv.WindowsLANIPEnv] = network.IP
	} else {
		env[runtimeenv.NativeLANIPEnv] = network.IP
	}
	data := func(p string) string { return filepath.Join(root, "data", p) }
	base := "http://127.0.0.1:" + port
	fleetAgentAddress := net.JoinHostPort("127.0.0.1", strconv.Itoa(nativedesktop.FleetAgentPort))
	fleetEndpoint := settings["FLEET_NODE_API_BASE_URL"]
	if fleetEndpoint == "" {
		hostname, err := os.Hostname()
		if err != nil {
			return err
		}
		fleetEndpoint = "https://" + net.JoinHostPort(hostname, servicePort("19443"))
	}
	defaults := map[string]string{
		"TIER0_RUNTIME_MODE":    "native",
		"TIER0_INSTALLATION_ID": id,
		// Center bootstrap requires HTTPS; avoid port-80 Noise upgrade probes
		// through desktop HTTP proxies during cold start and identity restore.
		"TS_FORCE_NOISE_443": "true",
		"SOURCE_OPCUA_PKI":   data("opcua/pki"),
		// Backend's shared schema still has numeric Video fields even without Vision services.
		"ZLM_RTSP_PORT": "554", "ZLM_STREAM_PORT": "554", "ZLM_RTC_PORT": "8000",
		"UNS_DB_URL": "postgres://postgres:" + env["PGPASSWORD"] + "@127.0.0.1:15432/edge?sslmode=disable", "SINK_DB_URL": "postgres://postgres:" + env["PGPASSWORD"] + "@127.0.0.1:15432/edge?sslmode=disable",
		"CACHE_DRIVER": product.ProfileFor(runtimeenv.Edition()).Adapters["cache"], "REDIS_ADDR": "", "WEB_DIR": filepath.Join(programRoot, "web"), "BACKEND_LOG_PATH": filepath.Join(root, "logs", "backend"), "BACKEND_LOG_MODE": "console",
		"FILESTORE_DRIVER": product.ProfileFor(runtimeenv.Edition()).Adapters["storage"], "FILESTORE_S3_ENDPOINT": "", "FILESTORE_S3_BOOTSTRAP_BUCKETS": "false",
		"LICENSE_DIR": data("license"), "MACHINE_ID_PATH": filepath.Join(root, "state", "machine-id"), "FILESTORE_LOCAL_ROOT": data("files"),
		"DATAINGEST_MQTT_BROKERS": "tcp://127.0.0.1:11883", "DATAINGEST_MQTT_USERNAME": "backend", "DATAINGEST_MQTT_PASSWORD": env["MQTT_BACKEND_PASSWORD"], "DATAINGEST_MQTT_CLIENT_ID": "edge_server_native_" + id, "DATAINGEST_ENABLED": "true",
		"NATIVE_BACKEND_URL": base, "NATIVE_MQTT_PORT": "11883", "NATIVE_MQTT_WS_PORT": "18083", "EMQX_API_KEY": "native", "EMQX_URL": "http://127.0.0.1:18083", "MQTT_WS_UPSTREAM_URL": "ws://127.0.0.1:18083/mqtt",
		"SOURCE_STREAM_NATS_URL": "nats://tier0:" + env["NATS_PASSWORD"] + "@127.0.0.1:14222", "SOURCE_RUNTIME_SOCKET": runtimeSocket(socketDir, id),
		"STREAM_EXECUTOR_MODE": "local", "STREAM_EXECUTOR_BINARY": filepath.Join(programRoot, "backend", binaryName("stream-executor")),
		// Keep the capacity of the previous single native executor socket.
		"STREAM_EXECUTOR_SLOTS": "1",
		"FLEET_AGENT_LOCAL_URL": "http://" + fleetAgentAddress, "FLEET_AGENT_HTTP_ADDR": fleetAgentAddress, "FLEET_AGENT_DATA_DIR": fleet.Agent, "FLEET_COLLAB_ENABLED": "true",
		"FLEET_IDENTITY_DIR": fleet.Identity, "FLEET_INGRESS_PORT": "19443", "FLEET_INGRESS_HOST": "127.0.0.1", "FLEET_NODE_API_BASE_URL": fleetEndpoint, "FLEET_BACKEND_INGRESS_PORT": "19443",
		"FLEET_USERSPACE_NETWORK_DIR": fleet.Network, "FLEET_NETWORK_SOCKS_ADDRESS": "127.0.0.1:19733", "FLEET_SSH_SOCKS_ADDRESS": "127.0.0.1:19733",
		// Use the same origin for desktop, LAN and single-port container installs.
		"APP_GATEWAY_ACCESS_MODE": "path", "APP_GATEWAY_SCHEME": "http", "APP_GATEWAY_LISTENER_SCHEME": "http", "APP_GATEWAY_EXTERNAL_HOST": "127.0.0.1", "APP_GATEWAY_EXTERNAL_PORT": port, "PRODUCT_VERSION": productVersion(programRoot),
	}
	if product.ProfileFor(runtimeenv.Edition()).AllowsCapability("app") {
		defaults["MCP_DOCKER_LOOPBACK"] = os.Getenv("MCP_DOCKER_LOOPBACK")
		defaults["APP_RUNTIME_ROOT"] = filepath.Join(root, "state", "apps")
		defaults["APP_NODE_BINARY"] = filepath.Join(programRoot, "node", binaryName("node"))
		defaults["APP_NPM_CLI"] = filepath.Join(programRoot, "node", "node_modules", "npm", "bin", "npm-cli.js")
		defaults["APP_PNPM_CLI"] = filepath.Join(programRoot, "node", "node_modules", "pnpm", "bin", "pnpm.cjs")
	}
	for k, v := range defaults {
		env[k] = v
		switch k {
		case "UNS_DB_URL", "SINK_DB_URL", "DATAINGEST_MQTT_BROKERS", "NATIVE_MQTT_PORT", "NATIVE_MQTT_WS_PORT", "EMQX_URL", "MQTT_WS_UPSTREAM_URL", "SOURCE_STREAM_NATS_URL", "FLEET_AGENT_LOCAL_URL", "FLEET_AGENT_HTTP_ADDR", "FLEET_INGRESS_PORT", "FLEET_BACKEND_INGRESS_PORT", "FLEET_NETWORK_SOCKS_ADDRESS", "FLEET_SSH_SOCKS_ADDRESS":
			env[k] = mapServicePorts(v)
		}
	}
	// Advertise the actual broker listener, including the instance's port offset.
	env["OS_MQTT_TCP_PORT"] = env["NATIVE_MQTT_PORT"]
	// The release revision comes from the same package manifest used for upgrades.
	delete(env, runtimeenv.NativePackageRevisionEnv)
	var release struct {
		Revision uint32 `json:"revision"`
	}
	if raw, err := os.ReadFile(filepath.Join(programRoot, "package.json")); err == nil && json.Unmarshal(raw, &release) == nil {
		env[runtimeenv.NativePackageRevisionEnv] = strconv.FormatUint(uint64(release.Revision), 10)
	}
	// User-supplied advertised URL is already absolute and must not be rewritten.
	env["FLEET_NODE_API_BASE_URL"] = fleetEndpoint
	// Keep OS runtime settings; never inherit another Enterprise's DB/Fleet/Docker configuration.
	inherited := map[string]string{}
	for _, k := range []string{"SYSTEMROOT", "WINDIR", "SYSTEMDRIVE", "COMSPEC", "PATH", "PATHEXT", "TEMP", "TMP", "USERPROFILE", "USERNAME", "USERDOMAIN", "APPDATA", "LOCALAPPDATA", "PROGRAMDATA", "PROGRAMFILES", "PROGRAMFILES(X86)", "PROCESSOR_ARCHITECTURE", "NUMBER_OF_PROCESSORS", "HOME", "USER", "TMPDIR", "LANG", "LC_ALL", "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY"} {
		if value, ok := os.LookupEnv(k); ok {
			inherited[k] = value
		}
	}
	for k, v := range env {
		inherited[k] = v
	}
	environment := []string{}
	for k, v := range inherited {
		environment = append(environment, k+"="+v)
	}
	job, err := newServiceJob()
	if err != nil {
		return err
	}
	defer closeJob(job)
	s := &supervisor{installationID: id, ctx: ctx, root: root, programRoot: programRoot, env: environment, job: job, failures: make(chan string, 20), progress: func(id, state, message string) {
		progress.Set(id, state, message)
		progress.Message = message
		publish()
	}}
	defer s.shutdown()
	if err := s.serveRuntime(); err != nil {
		return err
	}
	// 唯一的 Fleet Agent 先于 PostgreSQL、迁移和 Backend 启动；它始终使用原站点的身份和状态目录。
	if err := s.start("fleet", filepath.Join(programRoot, "backend", binaryName("fleet-agent"))); err != nil {
		fmt.Println("Fleet Agent start failed; retrying independently:", err)
	}
	go s.maintainFleet()
	platformURL := network.URL()
	startBusiness := func() error {
		if businessPreflightErr != nil {
			return businessPreflightErr
		}
		backendIdentity, err := runtimeenv.ReadArtifactIdentity(filepath.Join(programRoot, "backend", binaryName("backend")))
		if err != nil {
			return err
		}
		if backendIdentity != runtimeenv.Identity() {
			return errors.New("backend and launcher product identities differ")
		}
		for _, key := range []string{"PGPASSWORD", "NATS_PASSWORD", "APP_CREDENTIAL_KEY", "JWT_SECRET", "ADMIN_INITIAL_PASSWORD", "TENANT_PG_ROLE_SECRET", "SOURCE_CREDENTIAL_KEY"} {
			if settings[key] == "" {
				return fmt.Errorf("missing private setting %s", key)
			}
		}
		for _, dir := range []string{"license", "files"} {
			if err := os.MkdirAll(data(dir), 0700); err != nil {
				return err
			}
		}
		pgBin := filepath.Join(programRoot, "postgres", "bin")
		if _, err := os.Stat(data("postgres/PG_VERSION")); os.IsNotExist(err) {
			s.progress("postgres", "starting", supervisorMessage("正在初始化数据库；日志：initdb.log", "Initializing the database. See initdb.log."))
			if entries, e := os.ReadDir(data("postgres")); e == nil && len(entries) > 0 {
				return fmt.Errorf("partial database initialization; retained for diagnosis, refusing to overwrite")
			}
			passwordFile := filepath.Join(root, "state", "pg-password.tmp")
			if err := os.WriteFile(passwordFile, []byte(env["PGPASSWORD"]), 0600); err != nil {
				return err
			}
			err = s.once("initdb", filepath.Join(pgBin, binaryName("initdb")), "-D", data("postgres"), "-U", "postgres", "--encoding=UTF8", "--locale=C", "--auth=scram-sha-256", "--no-clean", "--pwfile="+passwordFile)
			os.Remove(passwordFile)
			if err != nil {
				return err
			}
			pgConf := "\nlisten_addresses = '127.0.0.1'\nport = " + servicePort("15432") + "\nshared_preload_libraries = 'timescaledb,pg_stat_statements'\nmax_connections = 100\nshared_buffers = '128MB'\n"
			f, err := os.OpenFile(data("postgres/postgresql.conf"), os.O_APPEND|os.O_WRONLY, 0600)
			if err != nil {
				return err
			}
			_, err = f.WriteString(pgConf)
			f.Close()
			if err != nil {
				return err
			}
		}
		if err := s.start("postgres", filepath.Join(pgBin, binaryName("postgres")), "-D", data("postgres")); err != nil {
			return err
		}
		if err := s.waitTCP(servicePort("15432")); err != nil {
			return err
		}
		// SELECT checks an existing DB; creation is only attempted when it is absent.
		var out []byte
		for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); {
			if s.stopRequested() {
				return context.Canceled
			}
			check := s.command(filepath.Join(pgBin, binaryName("psql")), "-h", "127.0.0.1", "-p", servicePort("15432"), "-U", "postgres", "-d", "postgres", "-tAc", "SELECT 1 FROM pg_database WHERE datname='edge'")
			out, err = check.Output()
			if err == nil {
				break
			}
			time.Sleep(500 * time.Millisecond)
		}
		if err != nil {
			return fmt.Errorf("database readiness: %w", err)
		}
		if strings.TrimSpace(string(out)) != "1" {
			if err := s.once("createdb", filepath.Join(pgBin, binaryName("createdb")), "-h", "127.0.0.1", "-p", servicePort("15432"), "-U", "postgres", "edge"); err != nil {
				return err
			}
		}
		s.progress("postgres", "ready", supervisorMessage("数据库连接检查通过", "Database connection verified"))
		natsConf := fmt.Sprintf("host: 127.0.0.1\nport: %s\nauthorization { user: tier0, password: %q }\njetstream { store_dir: %q, max_memory_store: %d, max_file_store: 8589934592 }\n", servicePort("14222"), env["NATS_PASSWORD"], filepath.ToSlash(data("nats")), runtimeenv.UNSEventStreamMaxBytes)
		natsFile := filepath.Join(root, "state", "nats.conf")
		if err := os.WriteFile(natsFile, []byte(natsConf), 0600); err != nil {
			return err
		}
		if err := s.start("nats", filepath.Join(programRoot, "nats", binaryName("nats-server")), "-c", natsFile); err != nil {
			return err
		}
		if err := s.waitTCP(servicePort("14222")); err != nil {
			return err
		}
		node := filepath.Join(programRoot, "node", binaryName("node"))
		if err := s.start("mqtt", node, filepath.Join(programRoot, "mqtt", "server.mjs")); err != nil {
			return err
		}
		if err := s.waitTCP(servicePort("11883")); err != nil {
			return err
		}
		if err := s.start("source-runtime", filepath.Join(programRoot, "backend", binaryName("source-runtime")),
			"--socket", env["SOURCE_RUNTIME_SOCKET"], "--pki", env["SOURCE_OPCUA_PKI"]); err != nil {
			return err
		}
		template, err := os.ReadFile(filepath.Join(programRoot, "backend", "backend.template.yaml"))
		if err != nil {
			return err
		}
		yaml := strings.Replace(string(template), "Host: 0.0.0.0", "Host: "+networkListenHost(network), 1)
		yaml = strings.Replace(yaml, "Port: 8080", "Port: "+port, 1)
		variable := regexp.MustCompile(`\$\{([A-Z0-9_]+)(?::-([^}]*))?\}`)
		yaml = variable.ReplaceAllStringFunc(yaml, func(value string) string {
			parts := variable.FindStringSubmatch(value)
			if v := inherited[parts[1]]; v != "" {
				return v
			}
			return parts[2]
		})
		if err := os.WriteFile(filepath.Join(root, "backend", "etc", "backend.yaml"), []byte(yaml), 0600); err != nil {
			return err
		}
		if err := s.start("backend", filepath.Join(programRoot, "backend", binaryName("backend")), "-f", filepath.Join(root, "backend", "etc", "backend.yaml")); err != nil {
			return err
		}
		client := &http.Client{Timeout: 3 * time.Second}
		readyURLs := []string{base + "/readyz"}
		platformURL = base
		if network.IP != "" {
			client.Transport = &http.Transport{}
			platformURL = network.URL()
			readyURLs = append(readyURLs, platformURL+"/readyz")
		}
		ready := false
		for deadline := time.Now().Add(3 * time.Minute); time.Now().Before(deadline); {
			if s.stopRequested() {
				return context.Canceled
			}
			select {
			case failure := <-s.failures:
				return fmt.Errorf("%s exited; inspect its log", failure)
			default:
			}
			ready = true
			for _, url := range readyURLs {
				resp, err := client.Get(url)
				if err != nil {
					ready = false
					break
				}
				resp.Body.Close()
				if resp.StatusCode != 200 {
					ready = false
					break
				}
			}
			if ready {
				break
			}
			time.Sleep(time.Second)
		}
		if !ready {
			return fmt.Errorf("backend readiness timed out")
		}
		s.progress("backend", "ready", supervisorMessage("HTTP 就绪检查通过", "HTTP readiness check passed"))
		if product.ProfileFor(runtimeenv.Edition()).AllowsCapability("app") {
			s.progress("apps", "ready", "原生 App 运行环境已初始化；已安装应用按保存状态恢复")
		}
		access := "URL: " + platformURL + "\nUsername: tier0\nInitial password: " + env["ADMIN_INITIAL_PASSWORD"] + "\n"
		if err := os.WriteFile(filepath.Join(root, "state", "LOGIN.txt"), []byte(access), 0600); err != nil {
			return err
		}
		fmt.Println("Tier0 native validation is ready:", platformURL, "\nLogin details:", filepath.Join(root, "state", "LOGIN.txt"))
		if err := finishInstall(); err != nil {
			return err
		}
		if commitNetwork != nil {
			if err := commitNetwork(); err != nil {
				return err
			}
		}
		return nil
	}
	if err := startBusiness(); err != nil {
		if failInstall != nil {
			failInstall(err)
		}
		if s.stopRequested() {
			return nil
		}
		fmt.Println("Business startup failed; Fleet management remains available:", err)
		progress.Phase, progress.Error = "failed", err.Error()
		progress.Message = supervisorMessage("业务启动失败；Fleet 管理保持运行，请查看日志", "Business startup failed; Fleet management remains available. Inspect the logs.")
		// 即使业务尚未启动，资源列表和受控日志仍保留；未通过启动预检时不开放业务启动操作。
		s.registerUnavailableServices()
		publish()
	} else {
		progress.Phase = "ready"
		s.mu.Lock()
		s.ready = true
		s.mu.Unlock()
		progress.Message = "Tier0 已就绪，可从托盘菜单打开平台"
		if runtime.GOOS == "linux" {
			progress.Message = "Tier0 Edge is ready. Use systemctl and journalctl to manage the service."
			go nativeupgrade.ReportAvailable(ctx, os.Stdout)
		}
		publish()
		if !noBrowser {
			var err error
			if desktopEdge() {
				err = openDesktop(ctx, root, "platform")
			} else {
				err = openBrowser(platformURL)
			}
			if err != nil {
				fmt.Println("Open browser:", err)
			}
		}
	}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case failure := <-s.failures:
			fmt.Println("Service exited; other services remain available:", failure)
		case <-ticker.C:
			if _, err := os.Stat(filepath.Join(root, "stop.request")); err == nil {
				os.Remove(filepath.Join(root, "stop.request"))
				return nil
			}
			// The desktop is a live service monitor, not just a startup transcript.
			// Reuse the registered runtime provider so remote controls and child
			// exits appear without granting the GUI another control endpoint.
			snapshot, e := s.List(ctx)
			if e == nil {
				backendReady := false
				for _, item := range snapshot.Items {
					state, message := item.State, ""
					if state == "running" {
						message = supervisorMessage("进程运行中；未提供独立就绪探针", "Process running. No separate readiness probe.")
						if item.Health == "ready" {
							state = "ready"
							message = supervisorMessage("本机端口检查通过", "Local port check passed")
						}
						if item.Health == "unavailable" {
							state = "failed"
							message = supervisorMessage("服务或其依赖未通过就绪检查", "The service or its dependencies are not ready.")
						}
						if item.ID == "backend" {
							backendReady = item.Health == "ready"
							if backendReady {
								message = supervisorMessage("HTTP 与业务依赖就绪检查通过", "HTTP and business dependencies are ready.")
							}
						}
					} else {
						message = nativeui.StateLabel(state)
					}
					progress.Set(item.ID, state, message)
				}
				s.mu.Lock()
				businessStarted := s.ready
				s.mu.Unlock()
				if businessStarted {
					progress.Phase, progress.Error = "ready", ""
					if !backendReady {
						progress.Phase = "failed"
						progress.Error = "Backend or a business dependency is unavailable; Fleet management remains available"
					}
				}
				for _, service := range progress.Services {
					if service.ID == "backend" {
						if service.State == "ready" {
							progress.Set("apps", "ready", "原生 App 运行环境可用；各应用状态请在平台查看")
						} else {
							progress.Set("apps", "unknown", "平台未就绪，无法确认应用运行环境")
						}
						break
					}
				}
				publish()
			}
		}
	}
}
func writeJSONAtomic(name string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(name+".tmp", data, 0600); err != nil {
		return err
	}
	return os.Rename(name+".tmp", name)
}

func (s *supervisor) command(exe string, args ...string) *exec.Cmd {
	c := exec.Command(exe, args...)
	c.Dir = filepath.Dir(exe)
	c.Env = s.env
	configureCommand(c)
	return c
}
func (s *supervisor) once(name, exe string, args ...string) error {
	c := exec.CommandContext(s.ctx, exe, args...)
	c.Dir = filepath.Dir(exe)
	c.Env = s.env
	configureCommand(c)
	f, err := newServiceLogWriter(filepath.Join(s.root, "logs", name+".log"))
	if err != nil {
		return err
	}
	defer f.Close()
	c.Stdout = f
	c.Stderr = f
	// A descendant may retain the pipe after the service exits. Bound log drain
	// so the supervisor can observe exits and complete stop/restart operations.
	c.WaitDelay = 5 * time.Second
	if err := startInJob(c, s.job); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	if err := c.Wait(); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}
func (s *supervisor) start(name, exe string, args ...string) error {
	s.mu.Lock()
	if s.services == nil {
		s.services = map[string]*managedService{}
	}
	s.services[name] = &managedService{exe: exe, args: args, item: fleetprotocol.RuntimeItem{ID: name, Name: name, State: "stopped", Health: "unknown"}}
	s.mu.Unlock()
	return s.startService(name)
}
func (s *supervisor) startService(name string) error {
	if err := s.ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	service := s.services[name]
	if service == nil || s.closing {
		return fmt.Errorf("RUNTIME_UNAVAILABLE")
	}
	if service.cmd != nil {
		return nil
	}
	fmt.Println("Starting", name)
	if !s.ready && name != "fleet" {
		s.progress(name, "starting", supervisorMessage("正在启动 ", "Starting ")+name)
	}
	c := s.command(service.exe, service.args...)
	if name == "source-runtime" {
		// Keep the host's DSN allowlists local to this child, including on restart.
		c.Env = append(c.Env[:len(c.Env):len(c.Env)],
			"TIER0_ODBC_READ_DSNS="+os.Getenv("TIER0_ODBC_READ_DSNS"),
			"TIER0_ODBC_WRITE_DSNS="+os.Getenv("TIER0_ODBC_WRITE_DSNS"))
	}
	if name == "fleet" {
		// ts_omit_useproxy omits WinHTTP hooks, but some tsnet transports
		// still clone Go's DefaultTransport (and its environment proxy).
		// Native Fleet has a direct control-plane policy; keep desktop proxy
		// settings for other children without inheriting them into the Agent.
		c.Env = make([]string, 0, len(s.env))
		for _, entry := range s.env {
			key, _, _ := strings.Cut(entry, "=")
			switch strings.ToUpper(key) {
			case "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY":
				continue
			}
			c.Env = append(c.Env, entry)
		}
		c.Env = append(c.Env, "TIER0_RUNTIME_URL="+s.runtimeURL, "TIER0_RUNTIME_TOKEN="+s.runtimeToken)
	}
	f, err := newServiceLogWriter(filepath.Join(s.root, "logs", name+".log"))
	if err != nil {
		return err
	}
	c.Stdout = f
	c.Stderr = f
	// A descendant may retain the pipe after the service exits. Bound log drain
	// so the supervisor can observe exits and complete stop/restart operations.
	c.WaitDelay = 5 * time.Second
	serviceJob, err := newServiceJob()
	if err != nil {
		f.Close()
		return err
	}
	if err := startInJob(c, s.job, serviceJob); err != nil {
		f.Close()
		closeJob(serviceJob)
		return fmt.Errorf("%s: %w", name, err)
	}
	service.cmd, service.job, service.done, service.stopping = c, serviceJob, make(chan struct{}), false
	if service.item.StartedAt != 0 {
		service.item.RestartCount++
	}
	service.item.PID, service.item.StartedAt, service.item.State = c.Process.Pid, time.Now().UnixMilli(), "running"
	if !s.ready && name != "fleet" {
		s.progress(name, "running", supervisorMessage("进程已启动", "Process started"))
	}
	go func() {
		waitErr := c.Wait()
		f.Close()
		s.mu.Lock()
		closeJob(service.job)
		service.job = 0
		service.cmd = nil
		service.item.PID = 0
		service.item.State = "stopped"
		if !service.stopping && waitErr != nil {
			service.item.State = "failed"
		}
		close(service.done)
		intentional := service.stopping
		s.mu.Unlock()
		// Agent 的退出由独立看护器处理，不让管理面的短暂重连中断业务启动。
		if !intentional && name != "fleet" {
			select {
			case s.failures <- name:
			default:
			}
		}
	}()
	return nil
}
func (s *supervisor) waitTCP(port string) error {
	for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); {
		if s.stopRequested() {
			return context.Canceled
		}
		select {
		case name := <-s.failures:
			return fmt.Errorf("%s exited; inspect logs", name)
		default:
		}
		c, err := net.DialTimeout("tcp", "127.0.0.1:"+port, time.Second)
		if err == nil {
			c.Close()
			id := map[string]string{servicePort("15432"): "postgres", servicePort("14222"): "nats", servicePort("11883"): "mqtt", servicePort("19732"): "fleet"}[port]
			if id != "" {
				s.progress(id, "ready", supervisorMessage("本机端口检查通过", "Local port check passed"))
			}
			return nil
		}
		time.Sleep(300 * time.Millisecond)
	}
	return fmt.Errorf("port %s did not become ready", port)
}

func (s *supervisor) stopRequested() bool {
	if s.ctx.Err() != nil {
		return true
	}
	_, err := os.Stat(filepath.Join(s.root, "stop.request"))
	return err == nil
}

func supervisorMessage(chinese, english string) string {
	if runtime.GOOS == "linux" {
		return english
	}
	if runtimeenv.IsEdge() {
		return nativeui.Localized(nativeui.DefaultLanguage(), english, chinese)
	}
	return chinese
}

func (s *supervisor) shutdown() {
	s.controlMu.Lock()
	defer s.controlMu.Unlock()
	s.mu.Lock()
	s.closing = true
	s.mu.Unlock()
	for _, name := range []string{"backend", "fleet", "source-runtime", "mqtt", "nats", "postgres"} {
		if err := s.stopService(name); err != nil {
			fmt.Println("Shutdown:", name, err)
		}
	}
}

// maintainFleet 只重启本安装登记的唯一 Agent，不重新生成凭据，也不重试数据库初始化或迁移。
// 显式退出仍由统一 shutdown 收口；连续失败退避至 30 秒，稳定运行一分钟后重置退避。
func (s *supervisor) maintainFleet() {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	delay := time.Second
	next := time.Now().Add(delay)
	for {
		select {
		case <-s.ctx.Done():
			return
		case now := <-ticker.C:
			s.controlMu.Lock()
			s.mu.Lock()
			service := s.services["fleet"]
			stopped := s.closing || service == nil || service.stopping
			running := service != nil && service.cmd != nil
			if running && now.Sub(time.UnixMilli(service.item.StartedAt)) >= time.Minute {
				delay = time.Second
			}
			s.mu.Unlock()
			if !stopped && !running && !now.Before(next) {
				if err := s.startService("fleet"); err != nil && s.ctx.Err() == nil {
					fmt.Println("Fleet Agent restart failed; retrying:", err)
				}
				next = now.Add(delay)
				delay = min(delay*2, 30*time.Second)
			}
			s.controlMu.Unlock()
		}
	}
}

// registerUnavailableServices 保留业务启动失败时的资源身份，允许查看已有日志，不绕过业务预检。
func (s *supervisor) registerUnavailableServices() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.services == nil {
		s.services = map[string]*managedService{}
	}
	for _, id := range []string{"postgres", "nats", "mqtt", "source-runtime", "backend"} {
		if s.services[id] == nil {
			s.services[id] = &managedService{item: fleetprotocol.RuntimeItem{ID: id, Name: id, State: "stopped", Health: "unavailable"}}
		}
	}
}
