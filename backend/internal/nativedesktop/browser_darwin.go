package nativedesktop

import (
	"context"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// macOS ships lsof. Select sockets owned by the desktop user and match the
// client end of this live connection, not the backend end or another tab.
func browserPeer(ctx context.Context, clientPort, serverPort int) bool {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	client := "127.0.0.1:" + strconv.Itoa(clientPort)
	out, err := exec.CommandContext(ctx, "/usr/sbin/lsof", "-nP", "+c", "0", "-F0cn",
		"-a", "-u", strconv.Itoa(os.Geteuid()), "-iTCP@"+client, "-sTCP:ESTABLISHED").Output()
	if err != nil {
		return false
	}
	return browserSocket(string(out), client+"->127.0.0.1:"+strconv.Itoa(serverPort))
}

func browserSocket(records, connection string) bool {
	var name string
	for field := range strings.SplitSeq(records, "\x00") {
		field = strings.TrimPrefix(field, "\n")
		switch {
		case strings.HasPrefix(field, "p"):
			name = ""
		case strings.HasPrefix(field, "c"):
			name = strings.TrimPrefix(field, "c")
		case field == "n"+connection:
			// Chromium network helpers may add a parenthesized service name.
			name, _, _ = strings.Cut(name, " (")
			switch name {
			case "com.apple.WebKit.Networking", "Safari", "firefox", "Firefox", "plugin-container",
				"Google Chrome Helper", "Microsoft Edge Helper", "Chromium Helper", "Brave Browser Helper",
				"Arc Helper", "Vivaldi Helper", "Opera Helper":
				return true
			}
			return false
		}
	}
	return false
}
