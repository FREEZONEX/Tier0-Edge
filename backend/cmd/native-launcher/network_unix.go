//go:build darwin || linux

package main

import (
	"backend/internal/runtimeenv"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
)

func pendingNetworkPath(root string) string {
	return filepath.Join(root, "state", "network.pending.json")
}

func readUnixNetwork(root string) (runtimeenv.NativeNetwork, error) {
	n, err := runtimeenv.ReadWindowsNetwork(root)
	if err != nil {
		return n, err
	}
	if _, err = os.Stat(runtimeenv.WindowsNetworkPath(root)); os.IsNotExist(err) {
		if _, err = os.Stat(filepath.Join(root, "state", "install-state.json")); err == nil {
			n.Mode = runtimeenv.NativeNetworkAll
		} else if !os.IsNotExist(err) {
			return n, err
		} else {
			n.Port, _ = strconv.Atoi(servicePort(runtimeenv.NativeDefaultHTTPPort))
			if runtime.GOOS == "linux" {
				configured, err := hasDesktopNetworkState(root)
				if err != nil {
					return n, err
				}
				if !configured {
					address, err := runtimeenv.SelectNativeLANAddress()
					if err != nil {
						return n, err
					}
					if address.IsValid() {
						n.Mode, n.IP = runtimeenv.WindowsNetworkLAN, address.String()
					}
				}
			}
		}
	} else if err != nil {
		return n, err
	}
	return n, nil
}

func resolveNativeNetwork(_ context.Context, root string) (runtimeenv.NativeNetwork, func() error, error) {
	path := pendingNetworkPath(root)
	n, err := runtimeenv.ReadNativeNetworkFile(path)
	if os.IsNotExist(err) {
		n, err = readUnixNetwork(root)
		if err != nil || n.Mode == runtimeenv.NativeNetworkAll {
			return n, nil, err
		}
		config := runtimeenv.WindowsNetworkPath(root)
		if _, err := os.Stat(config); os.IsNotExist(err) {
			return n, func() error { return writeJSONAtomic(config, n) }, nil
		} else {
			return n, nil, err
		}
	}
	if err != nil {
		return n, nil, err
	}
	return n, func() error { return os.Rename(path, runtimeenv.WindowsNetworkPath(root)) }, nil
}

func handleUnixNetwork() bool {
	if len(os.Args) < 3 || os.Args[1] != "--network" {
		return false
	}
	if err := unixNetworkCommand(os.Args[2], os.Args[3:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	return true
}

func unixNetworkCommand(action string, args []string) error {
	flags := flag.NewFlagSet("network "+action, flag.ContinueOnError)
	root := flags.String("root", "", "instance data directory")
	ip := flags.String("listen-ip", "", "IPv4 address on this machine")
	port := flags.Int("web-port", 0, "platform port")
	flags.IntVar(&requestedPortOffset, "port-offset", -1, "first-install internal port offset")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if os.Geteuid() == 0 || flags.NArg() != 0 {
		return errors.New("run the network command as the installing user")
	}
	var invalidValue bool
	flags.Visit(func(f *flag.Flag) {
		invalidValue = invalidValue || f.Name == "web-port" && *port == 0 || f.Name == "listen-ip" && *ip == ""
	})
	if invalidValue {
		return errors.New("provide an IPv4 address and a platform port in 1..65535")
	}
	encode := json.NewEncoder(os.Stdout)
	if action == "interfaces" {
		addresses, err := runtimeenv.WindowsInterfaceIPs()
		if err != nil {
			return err
		}
		return encode.Encode(addresses)
	}
	if !filepath.IsAbs(*root) {
		return errors.New("an absolute instance data directory is required")
	}
	if _, err := loadServicePorts(*root); err != nil {
		return err
	}
	n, err := readUnixNetwork(*root)
	if err != nil {
		return err
	}
	switch action {
	case "show":
		return encode.Encode(struct {
			runtimeenv.NativeNetwork
			URL string `json:"url"`
		}{n, n.URL()})
	case "discard":
		if err := os.Remove(pendingNetworkPath(*root)); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	case "check", "stage", "validate":
	default:
		return errors.New("unknown network command")
	}
	switch *ip {
	case "":
	case "0.0.0.0":
		n.Mode, n.IP = runtimeenv.NativeNetworkAll, ""
	case "127.0.0.1":
		n.Mode, n.IP = runtimeenv.WindowsNetworkLocal, ""
	default:
		n.Mode, n.IP = runtimeenv.WindowsNetworkCustom, *ip
	}
	if *port != 0 {
		n.Port = *port
	}
	if action == "validate" {
		return validateNativeNetwork(n, servicePortOffset)
	}
	if err := checkNativeNetwork(n, servicePortOffset); err != nil || action == "check" {
		return err
	}
	if err := os.MkdirAll(filepath.Join(*root, "state"), 0700); err != nil {
		return err
	}
	return writeJSONAtomic(pendingNetworkPath(*root), n)
}
