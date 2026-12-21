package readprofiles

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

func TestDataServicesRealReads(t *testing.T) {
	if os.Getenv("TIER0_DATA_FIXTURES") != "1" {
		t.Skip("requires preseeded disposable S3, Azure Blob and InfluxDB services")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	roots, e := x509.SystemCertPool()
	if e != nil {
		t.Fatal(e)
	}
	pem, e := os.ReadFile(os.Getenv("TIER0_FIXTURE_ROOT"))
	if e != nil || !roots.AppendCertsFromPEM(pem) {
		t.Fatal("test trust anchor unavailable")
	}
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}, Timeout: 5 * time.Second}
	defer client.CloseIdleConnections()
	for _, item := range []struct {
		profile, endpoint string
		settings          map[string]string
	}{
		{"amazon-s3", os.Getenv("TIER0_S3_FIXTURE"), map[string]string{"bucket": "events", "region": "us-east-1"}},
		{"azure-blob", os.Getenv("TIER0_BLOB_FIXTURE"), map[string]string{"container": "events"}},
		{"influxdb-v1", os.Getenv("TIER0_INFLUX1_FIXTURE"), map[string]string{"database": "factory", "measurement": "spindle"}},
		{"influxdb-v2", os.Getenv("TIER0_INFLUX2_FIXTURE"), map[string]string{"org": "factory", "bucket": "events", "measurement": "spindle"}},
	} {
		t.Run(item.profile, func(t *testing.T) {
			p, _ := Lookup(item.profile)
			duplex := os.Getenv("TIER0_DATA_DUPLEX_FIXTURE") == "1"
			if duplex {
				op := Mutations(p.ID)[0]
				args := map[string]string{}
				data := json.RawMessage(`{"points":[{"tags":{"device":"0007","source":"duplex"},"fields":{"value":32.875},"timestamp":"2025-01-01T00:00:07Z"}]}`)
				if op.Encoding == "object" {
					args["key"] = "duplex-0007.bin"
					data = json.RawMessage(`"qwD/"`)
				}
				plan, err := op.Build(p.ID, item.settings, args, nil, data)
				if err != nil {
					t.Fatal(err)
				}
				u, err := url.Parse(strings.TrimSuffix(item.endpoint, "/") + "/" + plan.Path)
				if err != nil {
					t.Fatal(err)
				}
				u.RawQuery = plan.Query.Encode()
				req, err := http.NewRequestWithContext(ctx, op.Method, u.String(), bytes.NewReader(plan.Body))
				if err != nil {
					t.Fatal(err)
				}
				for k, v := range plan.Headers {
					req.Header.Set(k, v)
				}
				switch p.ID {
				case "amazon-s3":
					if err = SignS3(req, "us-east-1", os.Getenv("TIER0_S3_ID"), os.Getenv("TIER0_S3_SECRET"), plan.Body); err != nil {
						t.Fatal(err)
					}
				case "azure-blob":
					req.Header.Set("x-ms-version", "2023-11-03")
					req.Header.Set("Authorization", "Bearer "+os.Getenv("TIER0_BLOB_TOKEN"))
				case "influxdb-v2":
					req.Header.Set("Authorization", "Token "+os.Getenv("TIER0_INFLUX_TOKEN"))
				}
				start := time.Now()
				resp, err := client.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				body, err := io.ReadAll(io.LimitReader(resp.Body, 65536))
				resp.Body.Close()
				if err != nil || resp.StatusCode < 200 || resp.StatusCode >= 300 {
					t.Fatalf("%s response %d %.180s", p.ID, resp.StatusCode, body)
				}
				t.Logf("duplex %s write %s", p.ID, time.Since(start))
			}

			for _, res := range p.Resources {
				args := DataParams(p.ID, res.ID)
				if res.ID == "object" {
					args = map[string]string{"key": "0007.bin", "offset": "4", "bytes": "2"}
					if duplex {
						args = map[string]string{"key": "duplex-0007.bin", "offset": "1", "bytes": "2"}
					}
				}
				plan, e := BuildData(p.ID, res.ID, item.settings, args)
				if e != nil {
					t.Fatal(e)
				}
				u, e := url.Parse(strings.TrimSuffix(item.endpoint, "/") + "/" + plan.Path)
				if e != nil {
					t.Fatal(e)
				}
				u.RawQuery = plan.Query.Encode()
				req, e := http.NewRequestWithContext(ctx, DataMethod(p.ID, res.ID), u.String(), bytes.NewReader(plan.Body))
				if e != nil {
					t.Fatal(e)
				}
				for k, v := range plan.Headers {
					req.Header.Set(k, v)
				}
				if len(plan.Body) > 0 {
					req.Header.Set("Content-Type", "application/json")
				}
				switch p.ID {
				case "amazon-s3":
					e = SignS3(req, "us-east-1", os.Getenv("TIER0_S3_ID"), os.Getenv("TIER0_S3_SECRET"))
					if e != nil {
						t.Fatal(e)
					}
				case "azure-blob":
					req.Header.Set("x-ms-version", "2023-11-03")
					req.Header.Set("Authorization", "Bearer "+os.Getenv("TIER0_BLOB_TOKEN"))
				case "influxdb-v2":
					req.Header.Set("Authorization", "Token "+os.Getenv("TIER0_INFLUX_TOKEN"))
				}
				started := time.Now()
				resp, e := client.Do(req)
				if e != nil {
					t.Fatal(e)
				}
				body, e := io.ReadAll(io.LimitReader(resp.Body, 1048577))
				resp.Body.Close()
				if e != nil || resp.StatusCode < 200 || resp.StatusCode >= 300 {
					t.Fatalf("%s %d: %.170s (%v)", res.ID, resp.StatusCode, body, e)
				}
				value, handled, e := DecodeData(p.ID, plan.Query, resp.Header, body)
				if e != nil {
					t.Fatal(e)
				}
				if res.ID == "object" {
					if resp.StatusCode != 206 || !handled || value.(map[string]any)["content"] != "AP8=" {
						t.Fatalf("range mismatch: %#v", value)
					}
				}
				if res.ID == "objects" {
					encoded, _ := json.Marshal(value)
					if !bytes.Contains(encoded, []byte("0007.bin")) {
						t.Fatalf("missing sample key: %s", encoded)
					}
				}
				if res.ID == "range" {
					raw := body
					if handled {
						raw, _ = json.Marshal(value)
					}
					if !bytes.Contains(raw, []byte("23.4")) || !bytes.Contains(raw, []byte("0007")) || duplex && !bytes.Contains(raw, []byte("32.875")) {
						t.Fatalf("missing sample: %.400s", raw)
					}
				}
				t.Logf("%s %s returned %d bytes in %s", p.ID, res.ID, len(body), time.Since(started))
			}
		})
	}
}
