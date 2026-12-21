package nativedesktop

import (
	"context"
	"encoding/binary"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

var getExtendedTCPTable = windows.NewLazySystemDLL("iphlpapi.dll").NewProc("GetExtendedTcpTable")

func browserPeer(ctx context.Context, clientPort, serverPort int) bool {
	if getExtendedTCPTable.Find() != nil {
		return false
	}
	const tcpTableOwnerPIDConnections = 4
	var table []byte
	var size uint32
	// Size probe, read, then one retry if the connection table grew.
	for attempt := 0; attempt < 3 && ctx.Err() == nil; attempt++ {
		code, _, _ := getExtendedTCPTable.Call(uintptr(unsafe.Pointer(unsafe.SliceData(table))),
			uintptr(unsafe.Pointer(&size)), 0, windows.AF_INET, tcpTableOwnerPIDConnections, 0)
		if code == uintptr(windows.ERROR_INSUFFICIENT_BUFFER) && size > 0 {
			table = make([]byte, size)
			continue
		}
		if code != 0 || len(table) < 4 {
			return false
		}
		// MIB_TCPTABLE_OWNER_PID has a DWORD count followed by six-DWORD
		// rows. Only the IPv4 addresses and ports use network byte order.
		const rowSize, established, loopback = 24, 5, 0x7f000001
		count := int(binary.LittleEndian.Uint32(table))
		table = table[4:]
		if count > len(table)/rowSize {
			return false
		}
		for i := range count {
			row := table[i*rowSize:]
			if binary.LittleEndian.Uint32(row) == established &&
				binary.BigEndian.Uint32(row[4:]) == loopback && int(binary.BigEndian.Uint16(row[8:])) == clientPort &&
				binary.BigEndian.Uint32(row[12:]) == loopback && int(binary.BigEndian.Uint16(row[16:])) == serverPort {
				return desktopBrowser(binary.LittleEndian.Uint32(row[20:])) && ctx.Err() == nil
			}
		}
		return false
	}
	return false
}

func desktopBrowser(pid uint32) bool {
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(process)
	var token windows.Token
	if windows.OpenProcessToken(process, windows.TOKEN_QUERY, &token) != nil {
		return false
	}
	defer token.Close()
	peer, err := token.GetTokenUser()
	if err != nil {
		return false
	}
	current, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil || !current.User.Sid.Equals(peer.User.Sid) {
		return false
	}
	path := make([]uint16, 32768)
	n := uint32(len(path))
	if windows.QueryFullProcessImageName(process, 0, &path[0], &n) != nil {
		return false
	}
	switch strings.ToLower(filepath.Base(windows.UTF16ToString(path[:n]))) {
	case "chrome.exe", "msedge.exe", "firefox.exe", "brave.exe", "opera.exe", "vivaldi.exe", "chromium.exe":
		return true
	}
	return false
}
