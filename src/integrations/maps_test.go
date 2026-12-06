package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// photonStub answers Photon's /api: the Texas Capitol for "capitol", the
// airport for "airport", nothing else; and /reverse: Congress Avenue
// downtown, nothing off the metro area (latitude over 31). It records the
// query.
func photonStub(t *testing.T, seen *string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/reverse" {
			if seen != nil {
				*seen = r.URL.RawQuery
			}
			if r.URL.Query().Get("lat") > "31" {
				_, _ = w.Write([]byte(`{"type":"FeatureCollection","features":[]}`))
				return
			}
			_, _ = w.Write([]byte(`{"type":"FeatureCollection","features":[{"geometry":{"coordinates":[-97.7431,30.2672]},"properties":{"housenumber":"110","street":"Congress Avenue","city":"Austin","state":"Texas"}}]}`))
			return
		}
		if r.URL.Path != "/api" {
			http.NotFound(w, r)
			return
		}
		if seen != nil {
			*seen = r.URL.RawQuery
		}
		q := strings.ToLower(r.URL.Query().Get("q"))
		var features []string
		if strings.Contains(q, "capitol") {
			features = append(features, `{"geometry":{"coordinates":[-97.7404,30.2747]},"properties":{"name":"Texas State Capitol","housenumber":"1100","street":"Congress Avenue","city":"Austin","state":"Texas"}}`)
		}
		if strings.Contains(q, "airport") {
			features = append(features, `{"geometry":{"coordinates":[-97.6664,30.1975]},"properties":{"name":"Austin-Bergstrom International Airport","street":"Presidential Boulevard","city":"Austin","state":"Texas"}}`)
		}
		_, _ = w.Write([]byte(`{"type":"FeatureCollection","features":[` + strings.Join(features, ",") + `]}`))
	}))
}

// osrmStub answers OSRM's /route/v1/driving: 10 miles in 20 minutes; no
// route to a point at 0,0.
func osrmStub(t *testing.T) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/route/v1/driving/") {
			http.NotFound(w, r)
			return
		}
		if strings.Contains(r.URL.Path, "0.000000,0.000000") {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"code":"NoRoute","routes":[]}`))
			return
		}
		_, _ = w.Write([]byte(`{"code":"Ok","routes":[{"distance":16093.44,"duration":1200.4}]}`))
	}))
}

// TestSuggest: Photon's features become places with US addresses, near the
// metro area's center; an empty text finds nothing without asking.
func TestSuggest(t *testing.T) {
	var seen string
	photon := photonStub(t, &seen)
	defer photon.Close()
	g := &geocoder{url: photon.URL, near: &Place{Lat: 30.2672, Lon: -97.7431}, limit: 5, client: &http.Client{Timeout: time.Second}}
	out, err := g.suggest(context.Background(), []byte(`{"text":"capitol"}`))
	if err != nil {
		t.Fatal(err)
	}
	got, _ := json.Marshal(out)
	if string(got) != `[{"label":"Texas State Capitol, 1100 Congress Avenue, Austin, TX","lat":30.2747,"lon":-97.7404}]` {
		t.Errorf("places: %s", got)
	}
	if !strings.Contains(seen, "lat=30.2672") || !strings.Contains(seen, "lon=-97.7431") || !strings.Contains(seen, "limit=5") {
		t.Errorf("the query: %s", seen)
	}
	seen = ""
	if out, err := g.suggest(context.Background(), []byte(`{"text":" "}`)); err != nil || len(out.([]Place)) != 0 || seen != "" {
		t.Errorf("an empty text: %v %v, asked %q", out, err, seen)
	}
}

// TestReverse: the nearest address at a point keeps the point; off the map
// there is none.
func TestReverse(t *testing.T) {
	var seen string
	photon := photonStub(t, &seen)
	defer photon.Close()
	g := &geocoder{url: photon.URL, limit: 5, client: &http.Client{Timeout: time.Second}}
	out, err := g.reverse(context.Background(), []byte(`{"lat":30.2675,"lon":-97.7428}`))
	if err != nil {
		t.Fatal(err)
	}
	got, _ := json.Marshal(out)
	if string(got) != `[{"label":"110 Congress Avenue, Austin, TX","lat":30.2675,"lon":-97.7428}]` {
		t.Errorf("places: %s", got)
	}
	if !strings.Contains(seen, "lat=30.2675") || !strings.Contains(seen, "limit=1") {
		t.Errorf("the query: %s", seen)
	}
	if out, err := g.reverse(context.Background(), []byte(`{"lat":40.7,"lon":-74}`)); err != nil || len(out.([]Place)) != 0 {
		t.Errorf("off the map: %v %v", out, err)
	}
}

// TestRoute: OSRM's route is meters and seconds, rounded; no route is an
// error, which the engine reports as the system unavailable.
func TestRoute(t *testing.T) {
	osrm := osrmStub(t)
	defer osrm.Close()
	r := &router{url: osrm.URL, client: &http.Client{Timeout: time.Second}}
	out, err := r.route(context.Background(), []byte(`{"fromLat":30.2747,"fromLon":-97.7404,"toLat":30.1975,"toLon":-97.6664}`))
	if err != nil || out != (Route{Meters: 16093, Seconds: 1200}) {
		t.Errorf("route: %+v %v", out, err)
	}
	if _, err := r.route(context.Background(), []byte(`{"fromLat":30.2747,"fromLon":-97.7404,"toLat":0,"toLon":0}`)); err == nil {
		t.Error("no route: no error")
	}
}
