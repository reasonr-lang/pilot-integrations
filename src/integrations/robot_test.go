package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// engineStub is the part of the engine the robot reads and answers: the
// candidates and the waiting jobs it is given, and the offers, refused for
// the units it is told are no longer free.
type engineStub struct {
	*httptest.Server
	mu        sync.Mutex
	units     []candidate
	jobs      []waitingJob
	busy      map[string]bool // units whose offer the model refuses
	offers    []string        // "<job> <unit>" in order, taken or not
	taken     []string
	noneFound []string
	queries   []string // the query strings of Candidates
}

func newEngineStub(t *testing.T) *engineStub {
	e := &engineStub{busy: map[string]bool{}}
	e.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Test role=matching") {
			http.Error(w, "not the robot", http.StatusUnauthorized)
			return
		}
		e.mu.Lock()
		defer e.mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/Dispatch.Unit/Candidates":
			e.queries = append(e.queries, r.URL.RawQuery)
			_ = json.NewEncoder(w).Encode(e.units)
		case r.Method == http.MethodGet && r.URL.Path == "/api/Dispatch.Job/Waiting":
			_ = json.NewEncoder(w).Encode(e.jobs)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/DriverFound"):
			var args struct{ UnitID string }
			body, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(body, &args)
			job := strings.Split(r.URL.Path, "/")[3]
			e.offers = append(e.offers, job+" "+args.UnitID)
			if e.busy[args.UnitID] {
				w.WriteHeader(http.StatusConflict)
				fmt.Fprint(w, `{"errors":[{"code":"wrongState"}]}`)
				return
			}
			e.taken = append(e.taken, job+" "+args.UnitID)
			fmt.Fprint(w, `{"status":"accepted"}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/NoDriverFound"):
			e.noneFound = append(e.noneFound, strings.Split(r.URL.Path, "/")[3])
			fmt.Fprint(w, `{"status":"accepted"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(e.Close)
	return e
}

// tableStub answers OSRM's table service: the distance is the straight
// line times 1.3, the time at 36 km/h; a point at latitude 0 has no road.
// Its route service is osrmStub's.
func tableStub(t *testing.T) *httptest.Server {
	routes := osrmStub(t)
	t.Cleanup(routes.Close)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/route/v1/driving/") {
			routes.Config.Handler.ServeHTTP(w, r)
			return
		}
		if !strings.HasPrefix(r.URL.Path, "/table/v1/driving/") {
			http.NotFound(w, r)
			return
		}
		var pts [][2]float64
		for _, p := range strings.Split(strings.TrimPrefix(r.URL.Path, "/table/v1/driving/"), ";") {
			lon, lat, _ := strings.Cut(p, ",")
			la, _ := strconv.ParseFloat(lat, 64)
			lo, _ := strconv.ParseFloat(lon, 64)
			pts = append(pts, [2]float64{la, lo})
		}
		ints := func(s string) []int {
			var out []int
			for _, x := range strings.Split(s, ";") {
				n, _ := strconv.Atoi(x)
				out = append(out, n)
			}
			return out
		}
		// OSRM's lists use ";", which Go's query parser refuses.
		q := map[string]string{}
		for _, kv := range strings.Split(r.URL.RawQuery, "&") {
			k, v, _ := strings.Cut(kv, "=")
			q[k] = v
		}
		src, dst := ints(q["sources"]), ints(q["destinations"])
		durations := make([][]*float64, len(src))
		distances := make([][]*float64, len(src))
		for i, a := range src {
			for _, b := range dst {
				if pts[a][0] == 0 || pts[b][0] == 0 {
					durations[i] = append(durations[i], nil)
					distances[i] = append(distances[i], nil)
					continue
				}
				m := haversine(pts[a], pts[b]) * 1.3
				s := m / 10
				durations[i] = append(durations[i], &s)
				distances[i] = append(distances[i], &m)
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": "Ok", "durations": durations, "distances": distances})
	}))
	t.Cleanup(s.Close)
	return s
}

// haversine is the distance between two points in meters.
func haversine(a, b [2]float64) float64 {
	rad := func(x float64) float64 { return x * math.Pi / 180 }
	dlat, dlon := rad(b[0]-a[0]), rad(b[1]-a[1])
	h := math.Sin(dlat/2)*math.Sin(dlat/2) + math.Cos(rad(a[0]))*math.Cos(rad(b[0]))*math.Sin(dlon/2)*math.Sin(dlon/2)
	return 2 * 6371000 * math.Asin(math.Sqrt(h))
}

func newRobot(t *testing.T, now time.Time) (*robot, *engineStub) {
	e := newEngineStub(t)
	s := &Service{Engine: e.URL, TestAuth: true, Roles: map[string]string{"Matching": "matching"}, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	zone, _ := time.LoadLocation("America/Chicago")
	b := &robot{s: s, osrm: tableStub(t).URL, client: &http.Client{Timeout: 5 * time.Second}, zone: zone, now: func() time.Time { return now }}
	return b, e
}

// The Capitol; the units are north of it.
var capitol = [2]float64{30.2747, -97.7404}

func north(km float64) (float64, float64) { return capitol[0] + km/111.2, capitol[1] }

func unit(id string, km float64, freeSince time.Time) candidate {
	lat, lon := north(km)
	return candidate{UnitID: id, Lat: lat, Lon: lon, FreeSince: freeSince}
}

func ask(t *testing.T, b *robot, req findDriverReq) *Reply {
	t.Helper()
	body, _ := json.Marshal(req)
	reply, err := b.findDriver(context.WithValue(context.Background(), requestKey{}, request{tenant: "default", key: "k"}), body)
	if err != nil {
		t.Fatal(err)
	}
	return reply
}

func job(exclude ...string) findDriverReq {
	return findDriverReq{JobID: "j1", Near: json.RawMessage(`"8948e"`), Lat: capitol[0], Lon: capitol[1], RideSeconds: 1800, InClass: "economy", Exclude: exclude}
}

func TestRobotFindsTheNearestUnit(t *testing.T) {
	noon := time.Date(2026, 12, 7, 18, 0, 0, 0, time.UTC)
	b, e := newRobot(t, noon)
	e.units = []candidate{
		unit("far", 3, noon.Add(-time.Hour)),
		unit("near", 1, noon),
		unit("excluded", 0.5, noon),
		unit("beyond", 4.5, noon), // 4.5 km by air, 5.85 by road
		{UnitID: "noroad", Lat: 0, Lon: 0, FreeSince: noon},
	}
	if reply := ask(t, b, job("excluded")); reply != nil {
		t.Fatalf("no answer expected after an offer the model took: %+v", reply)
	}
	if got := strings.Join(e.taken, ","); got != "j1 near" {
		t.Errorf("taken %q, want the nearest unit not excluded", got)
	}
	if q := e.queries[0]; !strings.Contains(q, "around=8948e") || !strings.Contains(q, "inClass=economy") || !strings.Contains(q, "rings=6") {
		t.Errorf("the candidates' query: %s", q)
	}
}

func TestRobotOffersTheNextWhenRefused(t *testing.T) {
	noon := time.Date(2026, 12, 7, 18, 0, 0, 0, time.UTC)
	b, e := newRobot(t, noon)
	e.units = []candidate{unit("a", 1, noon), unit("b", 2, noon)}
	e.busy["a"] = true
	ask(t, b, job())
	if got := strings.Join(e.offers, ","); got != "j1 a,j1 b" {
		t.Errorf("offers %q", got)
	}
	if got := strings.Join(e.taken, ","); got != "j1 b" {
		t.Errorf("taken %q", got)
	}
}

func TestRobotPrefersTheUnitFreeLongest(t *testing.T) {
	noon := time.Date(2026, 12, 7, 18, 0, 0, 0, time.UTC)
	b, e := newRobot(t, noon)
	// The same 10-second step to the pickup: the one free longest first.
	e.units = []candidate{unit("recent", 1.01, noon), unit("waiting", 1.02, noon.Add(-30*time.Minute))}
	ask(t, b, job())
	if got := strings.Join(e.taken, ","); got != "j1 waiting" {
		t.Errorf("taken %q", got)
	}
}

func TestRobotKeepsTheNextRideAhead(t *testing.T) {
	noon := time.Date(2026, 12, 7, 18, 0, 0, 0, time.UTC) // noon in Austin: the speed rate 1.3
	b, e := newRobot(t, noon)
	soon, later := noon.Add(30*time.Minute), noon.Add(2*time.Hour)
	busy := unit("busy", 1, noon.Add(-time.Hour))
	busy.UpcomingAt = &soon // 1800 s × 1.3 and the way: past the ride ahead
	free := unit("free", 2, noon)
	free.UpcomingAt = &later
	e.units = []candidate{busy, free}
	ask(t, b, job())
	if got := strings.Join(e.taken, ","); got != "j1 free" {
		t.Errorf("taken %q", got)
	}
}

func TestRobotFindsNoUnit(t *testing.T) {
	noon := time.Date(2026, 12, 7, 18, 0, 0, 0, time.UTC)
	b, e := newRobot(t, noon)
	e.units = []candidate{unit("beyond", 4.5, noon)}
	reply := ask(t, b, job())
	if reply == nil || reply.Path != "/api/Dispatch.Job/j1/NoDriverFound" {
		t.Fatalf("reply %+v", reply)
	}
	if len(e.queries) != 2 || !strings.Contains(e.queries[1], "rings=16") {
		t.Errorf("the robot looks farther before it gives up: %v", e.queries)
	}
	if reply := ask(t, b, findDriverReq{JobID: "j2"}); reply == nil || reply.Path != "/api/Dispatch.Job/j2/NoDriverFound" {
		t.Errorf("a job without a cell: %+v", reply)
	}
}

func TestRobotSpeedRate(t *testing.T) {
	b, _ := newRobot(t, time.Now())
	for _, c := range []struct {
		utc  int
		want float64
	}{{18, 1.3}, {4, 1.1}, {11, 1.1}, {12, 1.3}} { // 12, 22, 5 and 6 in Austin
		if got := b.speedRate(time.Date(2026, 12, 7, c.utc, 0, 0, 0, time.UTC)); got != c.want {
			t.Errorf("%d UTC: %v, want %v", c.utc, got, c.want)
		}
	}
}

func TestRobotOffersAUnitGoneFreeTheNearestJob(t *testing.T) {
	noon := time.Date(2026, 12, 7, 18, 0, 0, 0, time.UTC)
	b, e := newRobot(t, noon)
	lat1, lon1 := north(2)
	lat2, lon2 := north(0.5)
	e.jobs = []waitingJob{
		{JobID: "far", Lat: lat1, Lon: lon1, ClassCode: "economy", PickupAt: noon},
		{JobID: "van", Lat: lat2, Lon: lon2, ClassCode: "van", PickupAt: noon},
		{JobID: "near", Lat: lat2, Lon: lon2, ClassCode: "economy", PickupAt: noon},
	}
	body, _ := json.Marshal(findJobReq{UnitID: "u1", Near: json.RawMessage(`"8948e"`), Lat: capitol[0], Lon: capitol[1], InClass: "economy"})
	if _, err := b.findJob(context.WithValue(context.Background(), requestKey{}, request{tenant: "default"}), body); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(e.taken, ","); got != "near u1" {
		t.Errorf("taken %q", got)
	}
}

// TestRobotDemoDay: the model on reasonrd dev with this service as the
// robot (OSRM a stub of its table service) and the demo "A day of rides":
// six drivers on duty around downtown Austin, twelve rides for now. The
// robot offers each ride to a unit; the drivers take the offers and drive
// the rides; a unit free again gets a ride that waits. Every ride of the
// day is completed.
func TestRobotDemoDay(t *testing.T) {
	bin := reasonrd(t)
	src := model(t)
	addr := freeAddr(t)
	engine := "http://" + addr
	var logs strings.Builder
	s := &Service{Engine: engine, TestAuth: true, Roles: map[string]string{}, Log: slog.New(slog.NewTextHandler(&lockedWriter{w: &logs}, nil))}
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("the robot:\n%s", logs.String())
		}
	})
	zone, _ := time.LoadLocation("America/Chicago")
	withRobot(s, tableStub(t).URL, zone)
	svc := httptest.NewServer(s)
	defer svc.Close()
	run(t, engine, bin, "dev", "--listen", addr, "--watch", "0", "--integrations", "Matching="+svc.URL, src)
	if out, err := exec.Command(bin, "demo", "load", "A day of rides", "--tenant", "default", "--url", engine, src).CombinedOutput(); err != nil {
		t.Fatalf("the demo: %v\n%s", err, out)
	}
	admin := "Test role=admin"
	var units struct {
		Items []struct{ UnitID string }
	}
	if err := json.Unmarshal(get(t, engine, "/api/Dispatch.Unit/Units?size=50", admin), &units); err != nil || len(units.Items) != 6 {
		t.Fatalf("the units: %v %+v", err, units)
	}
	completed := func() int {
		var page struct{ Totals map[string]int }
		_ = json.Unmarshal(get(t, engine, "/api/Dispatch.Job/Board?size=1", admin), &page)
		return page.Totals["completed"]
	}
	steps := map[string]string{"confirmed": "Arrive", "arrived": "PickUp", "onBoard": "Complete"}
	deadline := time.Now().Add(robotDayLimit)
	for completed() < 12 {
		if time.Now().After(deadline) {
			t.Fatalf("%d rides of 12 completed in %s", completed(), robotDayLimit)
		}
		for _, u := range units.Items {
			driver := "Test actor=Auth.User:" + u.UnitID
			var shift struct {
				Offer     *string
				Job       *string
				JobStatus *string
			}
			_ = json.Unmarshal(get(t, engine, "/api/Dispatch.Unit/MyShift", driver), &shift)
			switch {
			case shift.Offer != nil:
				post(engine, "/api/Dispatch.Job/"+*shift.Offer+"/Accept", driver)
			case shift.Job != nil && shift.JobStatus != nil && steps[*shift.JobStatus] != "":
				post(engine, "/api/Dispatch.Job/"+*shift.Job+"/"+steps[*shift.JobStatus], driver)
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func get(t *testing.T, engine, path, auth string) []byte {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, engine+path, nil)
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

// post sends a driver's step; a step the job no longer wants is refused
// and the next round reads the shift again.
func post(engine, path, auth string) {
	req, _ := http.NewRequest(http.MethodPost, engine+path, strings.NewReader("{}"))
	req.Header.Set("Authorization", auth)
	req.Header.Set("Content-Type", "application/json")
	if resp, err := http.DefaultClient.Do(req); err == nil {
		resp.Body.Close()
	}
}

// robotDayLimit is how long the demo day may take.
var robotDayLimit = 2 * time.Minute

// lockedWriter is a writer for the log of goroutines.
type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}
