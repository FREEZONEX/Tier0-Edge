package industrialread_test

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	industrial "backend/internal/industrialread"
	"backend/internal/industrialread/wire"
	"github.com/stretchr/testify/require"
)

func TestIOLinkInvalidSamples(t *testing.T) {
	for _, body := range []string{
		`{"valid":false,"value":[0,0,0,0]}`, `{"valid":true,"value":[0,1]}`,
		`{"valid":true,"value":[0,null,1,2]}`, `{"valid":true,"value":[0,1,2,256]}`,
		`{"valid":true,"value":[127,128,0,0]}`, `{"valid":true,"value":"AAAAAA=="}`, strings.Repeat(" ", 16385),
		"redirect",
	} {
		master := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Host != "master.invalid:80" || r.URL.Path != "/iolink/v1/devices/master1port1/processdata/value" {
				t.Error("wrong host or path")
			}
			if body == "redirect" {
				http.Redirect(w, r, "/redirected", 302)
				return
			}
			fmt.Fprintf(w, `{"getData":{"ioLink":%s}}`, body)
		}))
		src, err := industrial.New("io-link", "http://master.invalid:80", []byte(`{}`))
		require.NoError(t, err)
		a := &industrial.Acquisition{PollIntervalMs: 1000, Points: []wire.ScalarPoint{{ID: "p", Address: "1:0:float32", Count: 1}}}
		values, err := src.SensorSnapshot(t.Context(), master.Listener.Addr().String(), a)
		master.Close()
		require.Error(t, err)
		require.Nil(t, values)
	}
}

func TestKeyenceIV2InvalidResults(t *testing.T) {
	for _, line := range []string{
		"ER,RT,03", "RT,00001,OK", "RT,32768,OK,01,OK,0000010",
		"RT,00001,OK,01,--,0000000", "RT,00001,OK,01,OK,0000001,01,NG,0000000",
		"RT,00001,OK,02,OK,0000001", "RT,00001,OK,01,OK,00000X1", strings.Repeat("0", 1025),
	} {
		addr := tcpFixture(t, func(c net.Conn) error {
			cmd, err := readN(c, 3)
			if err != nil || string(cmd) != "RT\r" {
				return fmt.Errorf("unexpected command")
			}
			return send(c, []byte(line+"\r"))
		})
		src, err := industrial.New("keyence-iv2", "tcp://"+addr, []byte(`{}`))
		require.NoError(t, err)
		a := &industrial.Acquisition{PollIntervalMs: 1000, Points: []wire.ScalarPoint{{ID: "r", Address: "result", Count: 1}, {ID: "v", Address: "tool:01:raw", Count: 1}}}
		values, err := src.SensorSnapshot(t.Context(), addr, a)
		require.Error(t, err)
		require.Nil(t, values)
	}
}
