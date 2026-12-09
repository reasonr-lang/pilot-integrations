package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// robot is the dispatch robot, the Matching system: a port of the legacy
// one. For a job it reads the units on duty of the job's class around the
// pickup (the model's Unit.Candidates, H3 rings nearer first), routes each
// to the pickup by OSRM's table, keeps the ones the legacy robot kept and
// offers the job to them in its order until the model takes one; for a
// unit gone free it reads the jobs that wait around it (Job.Waiting) and
// offers the unit the nearest.
type robot struct {
	s      *Service
	osrm   string // OSRM: http://localhost:5000
	client *http.Client
	zone   *time.Location   // the company's time: the speed of the night
	now    func() time.Time // the clock; time.Now
}

// The legacy robot's limits.
var (
	robotRings    = []int{6, 16} // grid steps of H3 cells at resolution 9: about 2 km, then 5 km
	robotMaxRoute = 5000.0       // meters to the pickup at most
)

type findDriverReq struct {
	JobID       string          `json:"jobId"`
	Near        json.RawMessage `json:"near"`
	Lat         float64         `json:"lat"`
	Lon         float64         `json:"lon"`
	RideSeconds int             `json:"rideSeconds"`
	InClass     string          `json:"inClass"`
	Exclude     []string        `json:"exclude"`
}

type findJobReq struct {
	UnitID  string          `json:"unitId"`
	Near    json.RawMessage `json:"near"`
	Lat     float64         `json:"lat"`
	Lon     float64         `json:"lon"`
	InClass string          `json:"inClass"`
}

// candidate is a unit of Unit.Candidates.
type candidate struct {
	UnitID     string     `json:"unitId"`
	Lat        float64    `json:"lat"`
	Lon        float64    `json:"lon"`
	FreeSince  time.Time  `json:"freeSince"`
	UpcomingAt *time.Time `json:"upcomingAt"`
}

// waitingJob is a job of Job.Waiting.
type waitingJob struct {
	JobID       string    `json:"jobId"`
	Lat         float64   `json:"lat"`
	Lon         float64   `json:"lon"`
	ClassCode   string    `json:"classCode"`
	RideSeconds int       `json:"rideSeconds"`
	PickupAt    time.Time `json:"pickupAt"`
}

// leg is a route by road: meters and seconds; ok false when OSRM found none.
type leg struct {
	meters, seconds float64
	ok              bool
}

// findDriver finds a unit for a job and offers it the job; the model
// refuses a unit no longer free, and the next one gets it.
func (b *robot) findDriver(ctx context.Context, body []byte) (*Reply, error) {
	var r findDriverReq
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, err
	}
	in := requestOf(ctx)
	path := "/api/Dispatch.Job/" + r.JobID
	if len(r.Near) == 0 || string(r.Near) == "null" {
		return &Reply{Path: path + "/NoDriverFound"}, nil
	}
	skip := map[string]bool{}
	for _, u := range r.Exclude {
		skip[u] = true
	}
	for _, rings := range robotRings {
		var found []candidate
		if err := b.read(ctx, in.tenant, "/api/Dispatch.Unit/Candidates", url.Values{
			"around": {cellParam(r.Near)}, "rings": {strconv.Itoa(rings)}, "inClass": {r.InClass},
		}, &found); err != nil {
			return nil, err
		}
		var units []candidate
		for _, c := range found {
			if !skip[c.UnitID] {
				units = append(units, c)
			}
		}
		if len(units) == 0 {
			continue
		}
		from := make([][2]float64, len(units))
		for i, u := range units {
			from[i] = [2]float64{u.Lat, u.Lon}
		}
		legs, err := b.table(ctx, from, [][2]float64{{r.Lat, r.Lon}})
		if err != nil {
			return nil, err
		}
		for _, i := range b.order(units, legs, r.RideSeconds) {
			if b.offer(in.tenant, path+"/DriverFound", map[string]string{"unitId": units[i].UnitID}) {
				return nil, nil
			}
		}
	}
	return &Reply{Path: path + "/NoDriverFound"}, nil
}

// order is the legacy robot's choice: the units with a route under 5 km,
// in time for their next ride ahead, by the time to the pickup in steps
// of 10 seconds, then the one free longest.
func (b *robot) order(units []candidate, legs [][]leg, rideSeconds int) []int {
	now := b.now()
	var keep []int
	for i, u := range units {
		l := legs[i][0]
		if !l.ok || l.meters >= robotMaxRoute {
			continue
		}
		if u.UpcomingAt != nil {
			// The ride and the way to it at the legacy speed rate must end
			// before the next ride ahead.
			busy := time.Duration((float64(rideSeconds)*b.speedRate(now) + l.seconds) * float64(time.Second))
			if !now.Add(busy).Before(*u.UpcomingAt) {
				continue
			}
		}
		keep = append(keep, i)
	}
	sort.SliceStable(keep, func(x, y int) bool {
		a, c := units[keep[x]], units[keep[y]]
		sa, sc := math.Ceil(legs[keep[x]][0].seconds/10), math.Ceil(legs[keep[y]][0].seconds/10)
		if sa != sc {
			return sa < sc
		}
		if !a.FreeSince.Equal(c.FreeSince) {
			return a.FreeSince.Before(c.FreeSince)
		}
		return a.UnitID < c.UnitID
	})
	return keep
}

// speedRate is how much longer than OSRM's time a ride takes: 1.1 at night
// (after 9 pm and before 6 am in the company's time), 1.3 by day.
func (b *robot) speedRate(now time.Time) float64 {
	h := now.In(b.zone).Hour()
	if h > 21 || h < 6 {
		return 1.1
	}
	return 1.3
}

// findJob offers a unit gone free the nearest job of its class that waits
// around it.
func (b *robot) findJob(ctx context.Context, body []byte) (*Reply, error) {
	var r findJobReq
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, err
	}
	if r.InClass == "" {
		return nil, nil
	}
	in := requestOf(ctx)
	var found []waitingJob
	if err := b.read(ctx, in.tenant, "/api/Dispatch.Job/Waiting", url.Values{
		"around": {cellParam(r.Near)}, "rings": {strconv.Itoa(robotRings[len(robotRings)-1])},
	}, &found); err != nil {
		return nil, err
	}
	var jobs []waitingJob
	for _, j := range found {
		if j.ClassCode == r.InClass {
			jobs = append(jobs, j)
		}
	}
	if len(jobs) == 0 {
		return nil, nil
	}
	to := make([][2]float64, len(jobs))
	for i, j := range jobs {
		to[i] = [2]float64{j.Lat, j.Lon}
	}
	legs, err := b.table(ctx, [][2]float64{{r.Lat, r.Lon}}, to)
	if err != nil {
		return nil, err
	}
	var keep []int
	for i := range jobs {
		if l := legs[0][i]; l.ok && l.meters < robotMaxRoute {
			keep = append(keep, i)
		}
	}
	sort.SliceStable(keep, func(x, y int) bool {
		sa, sc := math.Ceil(legs[0][keep[x]].seconds/10), math.Ceil(legs[0][keep[y]].seconds/10)
		if sa != sc {
			return sa < sc
		}
		return jobs[keep[x]].PickupAt.Before(jobs[keep[y]].PickupAt)
	})
	for _, i := range keep {
		if b.offer(in.tenant, "/api/Dispatch.Job/"+jobs[i].JobID+"/DriverFound", map[string]string{"unitId": r.UnitID}) {
			return nil, nil
		}
	}
	return nil, nil
}

// offer sends DriverFound: true when the model accepted it; a refusal (the
// unit is no longer free or has another offer, the job is taken) goes on
// to the next.
func (b *robot) offer(tenant, path string, args any) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	status, out, err := b.s.send(ctx, "Matching", tenant, &Reply{Path: path, Args: args})
	var res struct{ Status string }
	_ = json.Unmarshal([]byte(out), &res)
	if err == nil && status == http.StatusOK && res.Status == "accepted" {
		b.s.Log.Info("the robot's offer is taken", "command", path)
		return true
	}
	b.s.Log.Info("the robot's offer is refused", "command", path, "status", status, "body", out, "err", err)
	return false
}

// read calls a model query as the robot's role.
func (b *robot) read(ctx context.Context, tenant, path string, args url.Values, out any) error {
	b.s.init()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(b.s.Engine, "/")+path+"?"+args.Encode(), nil)
	if err != nil {
		return err
	}
	if err := b.s.authorize(ctx, req, "Matching", tenant); err != nil {
		return err
	}
	resp, err := b.s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: HTTP %d: %s", path, resp.StatusCode, bytes.TrimSpace(body))
	}
	return json.Unmarshal(body, out)
}

// table is OSRM's table service: the route of each origin to each
// destination.
func (b *robot) table(ctx context.Context, from, to [][2]float64) ([][]leg, error) {
	var points []string
	for _, p := range append(append([][2]float64{}, from...), to...) {
		points = append(points, strconv.FormatFloat(p[1], 'f', 6, 64)+","+strconv.FormatFloat(p[0], 'f', 6, 64))
	}
	idx := func(start, n int) string {
		var s []string
		for i := range n {
			s = append(s, strconv.Itoa(start+i))
		}
		return strings.Join(s, ";")
	}
	target := fmt.Sprintf("%s/table/v1/driving/%s?sources=%s&destinations=%s&annotations=duration,distance",
		strings.TrimRight(b.osrm, "/"), strings.Join(points, ";"), idx(0, len(from)), idx(len(from), len(to)))
	var res struct {
		Code      string       `json:"code"`
		Durations [][]*float64 `json:"durations"`
		Distances [][]*float64 `json:"distances"`
	}
	if err := getJSON(ctx, b.client, target, &res); err != nil {
		return nil, fmt.Errorf("osrm: %w", err)
	}
	if res.Code != "Ok" || len(res.Durations) != len(from) || len(res.Distances) != len(from) {
		return nil, fmt.Errorf("osrm: no table (%s)", res.Code)
	}
	out := make([][]leg, len(from))
	for i := range from {
		out[i] = make([]leg, len(to))
		for j := range to {
			if j < len(res.Durations[i]) && j < len(res.Distances[i]) && res.Durations[i][j] != nil && res.Distances[i][j] != nil {
				out[i][j] = leg{meters: *res.Distances[i][j], seconds: *res.Durations[i][j], ok: true}
			}
		}
	}
	return out, nil
}

// cellParam is a cell of the request as a query parameter: a JSON string
// unquoted, anything else as it is.
func cellParam(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return string(raw)
}

// withRobot answers the Matching system's requests on the engine's queries
// and OSRM.
func withRobot(s *Service, osrm string, zone *time.Location) {
	b := &robot{s: s, osrm: osrm, client: &http.Client{Timeout: 5 * time.Second}, zone: zone, now: time.Now}
	s.Roles["Matching"] = "matching"
	if s.Handlers == nil {
		s.Handlers = map[string]Handler{}
	}
	s.Handlers["Matching/findDriver"] = b.findDriver
	s.Handlers["Matching/findJob"] = b.findJob
}
