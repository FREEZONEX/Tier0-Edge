package opcdaruntime

import (
	"context"
	"net"
	"os"
	"testing"
	"time"
)

type simulatorDialer struct{}

func (simulatorDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	if host == "127.0.0.1" && port == "135" {
		address = net.JoinHostPort(host, "51350")
	}
	return (&net.Dialer{}).DialContext(ctx, network, address)
}

// TestSimulatorRead exercises the DCOM wire protocol against an explicitly
// configured OPC DA simulator. It never runs against a default remote host.
func TestSimulatorRejectsBadPassword(t *testing.T) {
	host := os.Getenv("OPCDA_TEST_HOST")
	if host == "" {
		t.Skip("set OPCDA_TEST_HOST and simulator credentials to run the integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client, err := connect(ctx, Config{
		Host: host, CLSID: os.Getenv("OPCDA_TEST_CLSID"),
		Username: os.Getenv("OPCDA_TEST_USER"), Password: "deliberately-incorrect", Timeout: 3 * time.Second,
	}, simulatorDialer{})
	if client != nil {
		client.Close(ctx)
	}
	if err == nil {
		t.Fatal("server accepted an incorrect password")
	}
}

func TestSimulatorRead(t *testing.T) {
	host := os.Getenv("OPCDA_TEST_HOST")
	if host == "" {
		t.Skip("set OPCDA_TEST_HOST and simulator credentials to run the integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	client, err := connect(ctx, Config{
		Host: host, CLSID: os.Getenv("OPCDA_TEST_CLSID"),
		Username: os.Getenv("OPCDA_TEST_USER"), Password: os.Getenv("OPCDA_TEST_PASSWORD"), Timeout: 5 * time.Second,
	}, simulatorDialer{})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer client.Close(ctx)
	readings, err := client.Read(ctx, []string{"Random.Int4", "Random.Real8"})
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(readings) != 2 {
		t.Fatalf("expected two readings, got %d", len(readings))
	}
	for _, reading := range readings {
		if reading.HRESULT < 0 || reading.Quality != QualityGood || reading.Value == nil || reading.SourceTimestamp.IsZero() {
			t.Errorf("invalid simulator reading: %+v", reading)
		} else {
			t.Logf("%s: value=%v quality=%d timestamp=%s", reading.ItemID, reading.Value, reading.QualityWord, reading.SourceTimestamp.Format(time.RFC3339Nano))
		}
	}
}
