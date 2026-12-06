package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// Place is an address and its point: Geo.Place of the model.
type Place struct {
	Label string  `json:"label"`
	Lat   float64 `json:"lat"`
	Lon   float64 `json:"lon"`
}

// Route is a route's length and time: Geo.Route of the model.
type Route struct {
	Meters  int `json:"meters"`
	Seconds int `json:"seconds"`
}

// geocoder is Geocoder.suggest on Photon (OpenStreetMap): the places whose
// address matches the text, best first, near a point when one is set.
type geocoder struct {
	url    string // Photon: http://localhost:2322
	near   *Place // the bias of the search: the metro area's center
	limit  int
	client *http.Client
}

func (g *geocoder) suggest(ctx context.Context, body []byte) (any, error) {
	var req struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	out := []Place{}
	if strings.TrimSpace(req.Text) == "" {
		return out, nil
	}
	q := url.Values{"q": {req.Text}, "limit": {strconv.Itoa(g.limit)}, "lang": {"en"}}
	if g.near != nil {
		q.Set("lat", strconv.FormatFloat(g.near.Lat, 'f', -1, 64))
		q.Set("lon", strconv.FormatFloat(g.near.Lon, 'f', -1, 64))
	}
	var fc struct {
		Features []struct {
			Geometry struct {
				Coordinates []float64 `json:"coordinates"` // [lon, lat]
			} `json:"geometry"`
			Properties map[string]any `json:"properties"`
		} `json:"features"`
	}
	if err := getJSON(ctx, g.client, strings.TrimRight(g.url, "/")+"/api?"+q.Encode(), &fc); err != nil {
		return nil, fmt.Errorf("photon: %w", err)
	}
	for _, f := range fc.Features {
		if len(f.Geometry.Coordinates) != 2 {
			continue
		}
		out = append(out, Place{Label: label(f.Properties), Lat: f.Geometry.Coordinates[1], Lon: f.Geometry.Coordinates[0]})
	}
	return out, nil
}

// reverse is Geocoder.reverse on Photon: the nearest address the map knows
// at a point, none off the map.
func (g *geocoder) reverse(ctx context.Context, body []byte) (any, error) {
	var req struct {
		Lat float64 `json:"lat"`
		Lon float64 `json:"lon"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	q := url.Values{
		"lat":   {strconv.FormatFloat(req.Lat, 'f', -1, 64)},
		"lon":   {strconv.FormatFloat(req.Lon, 'f', -1, 64)},
		"limit": {"1"},
		"lang":  {"en"},
	}
	var fc struct {
		Features []struct {
			Properties map[string]any `json:"properties"`
		} `json:"features"`
	}
	if err := getJSON(ctx, g.client, strings.TrimRight(g.url, "/")+"/reverse?"+q.Encode(), &fc); err != nil {
		return nil, fmt.Errorf("photon: %w", err)
	}
	out := []Place{}
	for _, f := range fc.Features {
		if l := label(f.Properties); l != "" {
			// The point stays the rider's: the pin is where they put it.
			out = append(out, Place{Label: l, Lat: req.Lat, Lon: req.Lon})
		}
	}
	return out, nil
}

// label writes a Photon feature as a US address: the name, the house
// number and the street, the city, the state's abbreviation.
func label(p map[string]any) string {
	get := func(k string) string { s, _ := p[k].(string); return strings.TrimSpace(s) }
	var parts []string
	street := strings.TrimSpace(get("housenumber") + " " + get("street"))
	if name := get("name"); name != "" && name != street {
		parts = append(parts, name)
	}
	if street != "" {
		parts = append(parts, street)
	}
	if city := get("city"); city != "" {
		parts = append(parts, city)
	}
	if st := get("state"); st != "" {
		parts = append(parts, stateCode(st))
	}
	return strings.Join(parts, ", ")
}

// stateCode is Texas → TX; other states as they are.
func stateCode(name string) string {
	if name == "Texas" {
		return "TX"
	}
	return name
}

// router is Routing.route on OSRM: the route by road between two points.
type router struct {
	url    string // OSRM: http://localhost:5000
	client *http.Client
}

func (r *router) route(ctx context.Context, body []byte) (any, error) {
	var req struct {
		FromLat float64 `json:"fromLat"`
		FromLon float64 `json:"fromLon"`
		ToLat   float64 `json:"toLat"`
		ToLon   float64 `json:"toLon"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	f := func(x float64) string { return strconv.FormatFloat(x, 'f', 6, 64) }
	target := fmt.Sprintf("%s/route/v1/driving/%s,%s;%s,%s?overview=false", strings.TrimRight(r.url, "/"), f(req.FromLon), f(req.FromLat), f(req.ToLon), f(req.ToLat))
	var res struct {
		Code   string `json:"code"`
		Routes []struct {
			Distance float64 `json:"distance"` // meters
			Duration float64 `json:"duration"` // seconds
		} `json:"routes"`
	}
	if err := getJSON(ctx, r.client, target, &res); err != nil {
		return nil, fmt.Errorf("osrm: %w", err)
	}
	if res.Code != "Ok" || len(res.Routes) == 0 {
		return nil, fmt.Errorf("osrm: no route (%s)", res.Code)
	}
	return Route{Meters: int(math.Round(res.Routes[0].Distance)), Seconds: int(math.Round(res.Routes[0].Duration))}, nil
}

func getJSON(ctx context.Context, client *http.Client, target string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusBadRequest {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}
