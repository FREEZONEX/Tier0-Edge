package main

import (
	"backend/internal/runtimeenv"
	"fmt"
	"net"
	"strconv"
)

func networkListenHost(network runtimeenv.NativeNetwork) string {
	if network.Mode == runtimeenv.NativeNetworkAll {
		return "0.0.0.0"
	}
	return runtimeenv.NativeWindowsHTTPHost
}

func validateNativeNetwork(network runtimeenv.NativeNetwork, offset int) error {
	if network.Mode != runtimeenv.NativeNetworkAll {
		if err := network.Validate(); err != nil {
			return err
		}
	} else if network.IP != "" || network.Firewall || network.Port < 1 || network.Port > 65535 {
		return fmt.Errorf("invalid network configuration")
	}
	port := strconv.Itoa(network.Port)
	for _, internal := range runtimeenv.NativeServicePorts() {
		if internal != runtimeenv.NativeDefaultHTTPPort {
			value, _ := strconv.Atoi(internal)
			if value+offset == network.Port {
				return fmt.Errorf("platform port %s conflicts with an internal service", port)
			}
		}
	}
	return nil
}

func checkNativeNetwork(network runtimeenv.NativeNetwork, offset int) error {
	if err := validateNativeNetwork(network, offset); err != nil {
		return err
	}
	port := strconv.Itoa(network.Port)
	if network.IP != "" {
		address := net.JoinHostPort(network.IP, port)
		listener, err := net.Listen("tcp4", address)
		if err != nil {
			return fmt.Errorf("cannot listen on %s: %w", address, err)
		}
		listener.Close()
	}
	return runtimeenv.CheckNativeServicePorts(networkListenHost(network), port, offset)
}
