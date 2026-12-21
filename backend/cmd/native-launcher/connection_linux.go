package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"time"

	"backend/internal/nativedesktop"
	"backend/internal/runtimeenv"

	qrcode "github.com/skip2/go-qrcode"
	"golang.org/x/term"
)

func linuxConnection(root, command string) error {
	if !runtimeenv.IsEdge() {
		return errors.New("this command is available in Tier0 Edge")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	action := nativedesktop.DeviceStatus
	switch command {
	case "connect", "prepare":
		action = nativedesktop.DeviceStart
	case "status", "summary":
	case "disconnect":
		action = "disconnect"
	default:
		return errors.New("use tier0 connect, tier0 connection status or tier0 disconnect")
	}
	last := ""
	background := func() error {
		fmt.Println("Authorization continues in the background. Run sudo tier0 connection status to check it.")
		return nil
	}
	for {
		result, err := nativedesktop.Request(ctx, root, action)
		if err != nil {
			if command == "connect" && ctx.Err() != nil {
				return background()
			}
			return fmt.Errorf("could not contact the local Edge service: %w", err)
		}
		if command == "disconnect" {
			fmt.Println("Disconnected. Local data is retained.")
			return nil
		}
		if command == "summary" {
			fmt.Println("Cloud: " + terminalText(result.Phase))
			if result.WorkspaceName != "" {
				fmt.Println("Workspace: " + terminalText(result.WorkspaceName))
			}
			if result.WorkspaceURL != "" {
				fmt.Println("Cloud URL: " + result.WorkspaceURL)
			}
			if result.Message != "" {
				fmt.Println(terminalText(result.Message))
			}
			printLinuxSync(result.Sync)
			return nil
		}
		if result.Phase != last {
			if err := printLinuxConnection(result); err != nil {
				return err
			}
			if command == "status" && result.Phase == "connected" {
				printLinuxSync(result.Sync)
			}
			last = result.Phase
		}
		if command != "connect" || (last != "waiting" && last != "connecting") {
			return nil
		}
		action = nativedesktop.DeviceStatus
		select {
		case <-ctx.Done():
			return background()
		case <-time.After(3 * time.Second):
		}
	}
}

func printLinuxConnection(result nativedesktop.Result) error {
	switch result.Phase {
	case "waiting":
		fmt.Printf("\nOpen this link or scan with your phone to authorize Tier0 Edge.\n%s\n", result.URL)
		if width, _, err := term.GetSize(int(os.Stdout.Fd())); err == nil {
			qrURL := result.URL
			if address, err := url.Parse(qrURL); err == nil && address.Scheme == "https" && address.Host != "" {
				// The scheme and hostname are case-insensitive and fit QR alphanumeric encoding.
				prefix := address.Scheme + "://" + address.Host
				if suffix, ok := strings.CutPrefix(qrURL, prefix); ok {
					qrURL = strings.ToUpper(prefix) + suffix
				}
			}
			if code, err := qrcode.New(qrURL, qrcode.Low); err == nil {
				fmt.Print(terminalQR(code.Bitmap(), width))
			}
		}
		fmt.Println("Waiting for authorization… Press Ctrl+C to return to the terminal.")
	case "connecting":
		fmt.Println("Connecting to the cloud and verifying Fleet registration…")
	case "connected":
		status := "Connected to the cloud"
		if result.WorkspaceName != "" {
			status += " · " + terminalText(result.WorkspaceName)
		}
		fmt.Println(status)
		if result.WorkspaceURL != "" {
			fmt.Println("Cloud: " + result.WorkspaceURL)
		}
	case "reconnecting":
		fmt.Println(result.Message)
	case "reauthorize":
		return errors.New(result.Message)
	case "failed":
		return errors.New(result.Message)
	case "unconfigured":
		fmt.Println("Cloud connection is not configured. Run tier0 connect.")
	default:
		return errors.New("the local Edge service returned an invalid connection status")
	}
	return nil
}

func printLinuxSync(sync *nativedesktop.SyncStatus) {
	if sync == nil {
		return
	}
	labels := map[string]string{"unknown": "status unavailable", "upToDate": "up to date", "pending": "pending", "partialFailure": "partial failure", "localOnly": "local storage only", "idle": "no collections"}
	label, ok := labels[sync.State]
	if !ok {
		label = "status unavailable"
	}
	fmt.Printf("Data sync: %s (pending %d; failed definitions %d, deliveries %d)\n", label, sync.Pending, sync.DefinitionsFailed, sync.DeliveriesFailed)
	if sync.DefinitionsFailed+sync.DeliveriesFailed > 0 {
		fmt.Println("Open the platform > Connect > Edge > Data sync for the affected scope.")
	}
}

// Cloud display names must not inject terminal control sequences.
func terminalText(value string) string {
	return strings.Map(func(r rune) rune {
		if r < 32 || r == 127 || r >= 128 && r <= 159 {
			return -1
		}
		return r
	}, value)
}

func terminalQR(pixels [][]bool, width int) string {
	// Keep two of the encoder's four quiet-zone modules for the terminal display.
	const inset = 2
	end := len(pixels) - inset
	if end-inset > width {
		return ""
	}
	var out strings.Builder
	for row := inset; row < end; row += 2 {
		// Fixed black modules on white, including the quiet zone, in either terminal theme.
		out.WriteString("\x1b[30;47m")
		for col := inset; col < end; col++ {
			top := pixels[row][col]
			bottom := row+1 < end && pixels[row+1][col]
			switch {
			case top && bottom:
				out.WriteRune('█')
			case top:
				out.WriteRune('▀')
			case bottom:
				out.WriteRune('▄')
			default:
				out.WriteByte(' ')
			}
		}
		out.WriteString("\x1b[0m\n")
	}
	return out.String()
}
