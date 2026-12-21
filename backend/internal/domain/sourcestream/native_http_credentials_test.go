package sourcestream

import (
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestNativeHTTPErrorOmitsAuthenticationQuery(t *testing.T) {
	for _, key := range []string{"access_token", "signature", "app_signature", "sign"} {
		t.Run(key, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			address := listener.Addr().String()
			listener.Close()
			secret := "actual+token/with=encoding"
			target := "http://" + address + "/api?" + url.Values{key: {secret}, "resource": {"orders"}}.Encode()
			_, err = http.Get(target)
			if err == nil {
				t.Fatal("connection must fail")
			}
			detail := NativeErrorInfo(err)
			if strings.Contains(detail.Message, secret) || strings.Contains(detail.Message, url.QueryEscape(secret)) {
				t.Fatal("credential leaked")
			}
			if !strings.Contains(detail.Message, "connection refused") || !strings.Contains(detail.Message, "resource=orders") {
				t.Fatalf("diagnostic lost: %s", detail.Message)
			}
			wrapped := WithNativeError(err, detail)
			var original *url.Error
			if !errors.As(wrapped, &original) || original.URL != target || !errors.Is(wrapped, err) {
				t.Fatal("original cause changed")
			}
		})
	}
}
