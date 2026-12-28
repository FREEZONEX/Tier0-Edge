// source-runtime hosts every out-of-process protocol adapter behind one private
// Unix socket. No DB or script initialization is performed in this process.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	goruntime "runtime"
	"strconv"
	"syscall"
	"time"

	"backend/internal/infra/localipc"
	"backend/internal/infra/odbcruntime"
	"backend/internal/infra/sourceprotocol"
	"backend/internal/infra/sourceprotocol/opcuaruntime"
	"backend/internal/infra/sourceruntime"
	"backend/internal/runtimeenv"
)

// defaultPKIRoot is where the runtime image carries the certificate store.
const defaultPKIRoot = "/var/lib/source-opcua/pki"

func main() {
	if runtimeenv.IdentityQuery() {
		return
	}
	socket := flag.String("socket", "/run/source-runtime/runtime.sock", "private Unix socket")
	socketMode := flag.Uint("socket-mode", 0600, "Unix socket permissions: 0600, or 0660 for an authorized peer group")
	pki := flag.String("pki", "", "OPC UA certificate store root (default "+defaultPKIRoot+" or SOURCE_OPCUA_PKI)")
	health := flag.Bool("health", false, "check private runtime readiness")
	flag.Parse()
	if *health {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := sourceruntime.Ready(ctx, *socket); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	root := *pki
	if root == "" {
		root = envOr("SOURCE_OPCUA_PKI", defaultPKIRoot)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := serve(ctx, *socket, root, os.FileMode(*socketMode)); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func envOr(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

// envInt reads a positive integer setting, falling back on absence or junk.
func envInt(name string, fallback int) int {
	value, err := strconv.Atoi(os.Getenv(name))
	if err != nil || value <= 0 {
		return fallback
	}
	return value
}

// protocols lists every adapter this process serves. A new protocol is one more
// entry here; it needs no image, service or socket of its own.
func protocols(ocua *opcuaruntime.Adapter) []sourceruntime.Protocol {
	protocols := []sourceruntime.Protocol{
		{Name: "modbus", Handler: sourceprotocol.NewModbusRuntime()},
		{Name: "odbc", Handler: odbcruntime.New()},
		{Name: "opcda", Handler: sourceprotocol.NewFieldbusRuntime(sourceprotocol.NewOPCDAHandler())},
		// The fieldbus adapters share one wire contract; each adds only its
		// protocol implementation.
		{Name: "s7", Handler: sourceprotocol.NewFieldbusRuntime(sourceprotocol.NewS7Handler())},
		{Name: "knxnet-ip", Handler: sourceprotocol.NewFieldbusRuntime(sourceprotocol.NewKNXHandler())},
		{Name: "bacnet-ip", Handler: sourceprotocol.NewFieldbusRuntime(sourceprotocol.NewBACnetHandler())},
		{Name: "snmp", Handler: sourceprotocol.NewFieldbusRuntime(sourceprotocol.NewSNMPHandler())},
	}
	for _, handler := range sourceprotocol.IndustrialReadHandlers() {
		protocols = append(protocols, sourceruntime.Protocol{Name: string(handler.Protocol()), Handler: sourceprotocol.NewFieldbusRuntime(handler)})
	}
	if ocua != nil {
		protocols = append(protocols, sourceruntime.Protocol{Name: "opcua", Handler: ocua})
	}
	return protocols
}

func serve(ctx context.Context, socket, pkiRoot string, socketMode os.FileMode) error {
	if socketMode != 0600 && socketMode != 0660 {
		return errors.New("socket mode must be 0600 or 0660")
	}
	cfg := opcuaruntime.Config{
		PKIRoot:         pkiRoot,
		ManagedPort:     envInt("SOURCE_OPCUA_SERVER_PORT", 4841),
		ManagedHostname: os.Getenv("SOURCE_OPCUA_SERVER_HOSTNAME"),
	}
	managed, err := opcuaruntime.NewManagedServer(cfg)
	if err != nil {
		return err
	}
	ocua, err := opcuaruntime.New(cfg, managed)
	if err != nil {
		return err
	}
	runtime, err := sourceruntime.New(protocols(ocua)...)
	if err != nil {
		return err
	}
	defer runtime.Close()
	listener, err := localipc.Listen(socket)
	if err != nil {
		return err
	}
	defer listener.Close()
	// Windows 命名管道的权限由 localipc.Listen 的 SID/SYSTEM DACL 设置。
	if goruntime.GOOS != "windows" {
		if err := os.Chmod(socket, socketMode); err != nil {
			return err
		}
	}
	server := &http.Server{
		Handler: runtime, ReadHeaderTimeout: 2 * time.Second, IdleTimeout: 30 * time.Second,
		MaxHeaderBytes: 16 * 1024,
		BaseContext:    func(net.Listener) context.Context { return ctx },
	}
	go func() {
		<-ctx.Done()
		// Close transports as well as leases so an unacknowledged watch cannot
		// prevent a bounded shutdown. Device writes are never replayed.
		runtime.Close()
		_ = server.Close()
	}()
	err = server.Serve(listener)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
