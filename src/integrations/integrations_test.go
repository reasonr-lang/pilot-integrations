package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestRide: the Fareline model (pilot-model of the version make deps
// checks out, or PILOT_MODEL — a checkout of it) on the reasonrd engine
// with this integration service instead of fakes, on stubs of Photon and
// OSRM — an operator books a ride, and its addresses, route and fare come
// from the map. jwt is the ../../engine.yaml configuration (HS256 tokens), dev
// is reasonrd dev --integrations and the service's --test-auth. It needs
// reasonrd in PATH (or REASONRD — the path to it).
func TestRide(t *testing.T) {
	bin := reasonrd(t)
	src := model(t)
	photon, osrm := photonStub(t, nil), osrmStub(t)
	defer photon.Close()
	defer osrm.Close()
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	t.Run("jwt", func(t *testing.T) {
		secret := hex(32)
		engine := "http://" + freeAddr(t)
		svc, err := newService(engine, secret, photon.URL, osrm.URL, "30.2672,-97.7431", quiet)
		if err != nil {
			t.Fatal(err)
		}
		integrations := httptest.NewServer(svc)
		defer integrations.Close()
		start(t, bin, engine, integrations.URL, secret, src)
		claims := map[string]any{"tid": "default", "roles": []string{"admin"}, "exp": time.Now().Add(time.Hour).Unix()}
		ride(t, engine, "Bearer "+signHS256([]byte(secret), claims))
	})
	t.Run("dev", func(t *testing.T) {
		addr := freeAddr(t)
		engine := "http://" + addr
		svc, err := newService(engine, "", photon.URL, osrm.URL, "", quiet)
		if err != nil {
			t.Fatal(err)
		}
		svc.TestAuth = true
		integrations := httptest.NewServer(svc)
		defer integrations.Close()
		run(t, engine, bin, "dev", "--listen", addr, "--watch", "0",
			"--integrations", "Geocoder="+integrations.URL+",Routing="+integrations.URL, src)
		ride(t, engine, "Test role=admin")
	})
}

// ride books a ride from the Capitol to the airport in economy through the
// Office as an operator does (the app API: the model API publishes no
// method yet): 10 miles in 20 minutes at $3 + $1.50 a mile + $0.30 a
// minute is $24.
func ride(t *testing.T, engine, admin string) {
	call(t, engine, "/app/Office/Pricing.Rates/RateCard.Set", admin,
		`{"target":"economy","args":{"baseFare":"3","perMile":"1.5","perMinute":"0.3","minimumFare":"8"}}`)
	out := call(t, engine, "/app/Office/Booking.BookRide/Ride.Book", admin,
		`{"args":{"riderName":"Emma Wilson","riderPhone":"+15125550123","pickupAddress":"Texas Capitol","dropoffAddress":"Airport","vehicleClass":"economy"}}`)
	var booked struct{ Status, ID string }
	if err := json.Unmarshal(out, &booked); err != nil || booked.Status != "accepted" || booked.ID == "" {
		t.Fatalf("Book: %s", out)
	}
	req, _ := http.NewRequest(http.MethodGet, engine+"/app/Office/Booking.RideCard?rideId="+booked.ID, nil)
	req.Header.Set("Authorization", admin)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	var screen struct {
		Nodes map[string]struct {
			Data json.RawMessage
		}
	}
	if err := json.Unmarshal(body, &screen); err != nil {
		t.Fatalf("the ride card: %s", body)
	}
	type details struct {
		Pickup, Dropoff string
		Miles, Fare     string
		Minutes         int
	}
	var d details
	for _, n := range screen.Nodes {
		var x details
		if json.Unmarshal(n.Data, &x) == nil && x.Pickup != "" {
			d = x
		}
	}
	if d != (details{Pickup: "Texas State Capitol, 1100 Congress Avenue, Austin, TX", Dropoff: "Austin-Bergstrom International Airport, Presidential Boulevard, Austin, TX",
		Miles: "10", Fare: "24", Minutes: 20}) {
		t.Errorf("the ride: %s", body)
	}
}

// reasonrd is the path to the engine server; without it the test is skipped.
func reasonrd(t *testing.T) string {
	if testing.Short() {
		t.Skip("running reasonrd")
	}
	if p := os.Getenv("REASONRD"); p != "" {
		return p
	}
	p, err := exec.LookPath("reasonrd")
	if err != nil {
		t.Skip("no reasonrd in PATH")
	}
	return p
}

// model is the sources of the Fareline model: PILOT_MODEL or .deps/pilot-model
// (make deps: pilot-model at the version of the Makefile, its modules in
// the module cache).
func model(t *testing.T) string {
	dir := os.Getenv("PILOT_MODEL")
	if dir == "" {
		dir = filepath.Join("..", "..", ".deps", "pilot-model")
	}
	src, err := filepath.Abs(filepath.Join(dir, "src"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(src); err != nil {
		t.Fatalf("the model: %v (make deps)", err)
	}
	return src
}

// start starts reasonrd with the ../../engine.yaml configuration: the ingress
// and integration service addresses are the test's own.
func start(t *testing.T, bin, engine, integrations, secret, src string) {
	cfg, err := os.ReadFile(filepath.Join("..", "..", "engine.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	text := strings.Replace(string(cfg), `listen: ":8080"`, fmt.Sprintf("listen: %q", strings.TrimPrefix(engine, "http://")), 1)
	text = strings.Replace(text, "url: http://localhost:8090", "url: "+integrations, 1)
	path := filepath.Join(t.TempDir(), "engine.yaml")
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	der, _ := x509.MarshalPKCS8PrivateKey(key)
	master := make([]byte, 32)
	_, _ = rand.Read(master)
	t.Setenv("FARELINE_JWT_SECRET", secret)
	t.Setenv("REASONR_MASTER_KEY", base64.StdEncoding.EncodeToString(master))
	t.Setenv("REASONR_INTEGRATIONS_KEY", string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})))
	run(t, engine, bin, "--config", path, "--model", src)
}

// run starts reasonrd with the arguments args and waits for its ingress engine.
func run(t *testing.T, engine, bin string, args ...string) {
	var log strings.Builder
	cmd := exec.Command(bin, args...)
	cmd.Stdout, cmd.Stderr = &log, &log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Signal(os.Interrupt)
		_ = cmd.Wait()
		if t.Failed() {
			t.Logf("reasonrd:\n%s", log.String())
		}
	})
	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if resp, err := http.Get(engine + "/readyz"); err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("reasonrd did not start:\n%s", log.String())
		}
	}
}

func call(t *testing.T, engine, path, auth, body string) []byte {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, engine+path, strings.NewReader(body))
	req.Header.Set("Authorization", auth)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("%s: %d %s", path, resp.StatusCode, out)
	}
	return out
}

func freeAddr(t *testing.T) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

func hex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return fmt.Sprintf("%x", b)
}
