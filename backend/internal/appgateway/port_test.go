package appgateway

import (
	"context"
	"net"
	"strconv"
	"testing"

	"backend/internal/config"
	"backend/internal/testkit"
)

func TestIsPortAvailable(t *testing.T) {
	// 找一个当前可用的端口
	ln, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatalf("无法获取可用端口: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	if !IsPortAvailable(port) {
		t.Fatalf("端口 %d 关闭后应可用", port)
	}

	// 重新占用该端口
	occupy, err := net.Listen("tcp", net.JoinHostPort("", strconv.Itoa(port)))
	if err != nil {
		t.Fatalf("无法占用端口 %d: %v", port, err)
	}
	defer occupy.Close()

	if IsPortAvailable(port) {
		t.Fatalf("端口 %d 被占用时应不可用", port)
	}
}

func TestAllocatePort_PostgreSQL(t *testing.T) {
	testkit.NewTestDB(t)
	listener, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	available := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()

	conf := config.Config{
		AppGateway: config.AppGatewayConfig{
			PortRangeStart: available,
			PortRangeEnd:   available,
		},
	}

	port, err := AllocatePort(context.Background(), conf, nil)
	if err != nil {
		t.Fatalf("AllocatePort failed: %v", err)
	}
	if port < conf.AppGateway.PortRangeStart || port > conf.AppGateway.PortRangeEnd {
		t.Fatalf("allocated port %d out of range", port)
	}
}
