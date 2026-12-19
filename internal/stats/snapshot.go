package stats

import "sort"

// maxClients caps how many clients one snapshot lists (busiest first).
const maxClients = 100

// Snapshot is what GET /admin/v1/stats returns and the dashboard draws.
type Snapshot struct {
	WindowSeconds int      `json:"window_seconds"`
	Now           int64    `json:"now"`       // Redis time, unix seconds
	Instances     int64    `json:"instances"` // instances that flushed in the last few seconds
	Totals        Totals   `json:"totals"`
	Series        []Point  `json:"series"`  // one point per second, oldest first
	Clients       []Client `json:"clients"` // busiest first, at most maxClients
	// ClientsTotal is how many distinct clients were seen, which can exceed len(Clients).
	ClientsTotal int `json:"clients_total"`
}

// Totals are the window-wide counts and rates for all clients together.
type Totals struct {
	Allowed     int64   `json:"allowed"`
	Denied      int64   `json:"denied"`
	AllowRate   float64 `json:"allow_rate"` // per second, averaged over the window
	DenyRate    float64 `json:"deny_rate"`
	DenyPercent float64 `json:"deny_percent"`
}

// Point is one second of traffic.
type Point struct {
	T       int64 `json:"t"` // unix second
	Allowed int64 `json:"allowed"`
	Denied  int64 `json:"denied"`
}

// Client is one client's traffic over the window.
type Client struct {
	Key         string  `json:"key"`
	Allowed     int64   `json:"allowed"`
	Denied      int64   `json:"denied"`
	AllowRate   float64 `json:"allow_rate"`
	DenyRate    float64 `json:"deny_rate"`
	DenyPercent float64 `json:"deny_percent"`
}

// aggregate folds per-second hashes (oldest first, the last one being second
// now-1) into a Snapshot. It is pure so it can be tested without Redis.
func aggregate(now int64, buckets []map[string]string, instances int64) Snapshot {
	window := len(buckets)
	snap := Snapshot{
		WindowSeconds: window,
		Now:           now,
		Instances:     instances,
		Series:        make([]Point, window),
		Clients:       []Client{},
	}
	perClient := make(map[string]*Client)

	for i, h := range buckets {
		p := Point{T: now - int64(window) + int64(i)}
		for field, raw := range h {
			if len(field) < 3 || field[1] != ':' || (field[0] != 'a' && field[0] != 'd') {
				continue // not one of ours
			}
			n, ok := parseCount(raw)
			if !ok {
				continue
			}
			key := field[2:]
			c := perClient[key]
			if c == nil {
				c = &Client{Key: key}
				perClient[key] = c
			}
			switch field[0] {
			case 'a':
				c.Allowed += n
				p.Allowed += n
			case 'd':
				c.Denied += n
				p.Denied += n
			}
		}
		snap.Series[i] = p
		snap.Totals.Allowed += p.Allowed
		snap.Totals.Denied += p.Denied
	}

	w := float64(window)
	snap.Totals.AllowRate = float64(snap.Totals.Allowed) / w
	snap.Totals.DenyRate = float64(snap.Totals.Denied) / w
	snap.Totals.DenyPercent = percent(snap.Totals.Denied, snap.Totals.Allowed+snap.Totals.Denied)

	all := make([]Client, 0, len(perClient))
	for _, c := range perClient {
		c.AllowRate = float64(c.Allowed) / w
		c.DenyRate = float64(c.Denied) / w
		c.DenyPercent = percent(c.Denied, c.Allowed+c.Denied)
		all = append(all, *c)
	}
	sort.Slice(all, func(i, j int) bool {
		ti, tj := all[i].Allowed+all[i].Denied, all[j].Allowed+all[j].Denied
		if ti != tj {
			return ti > tj
		}
		return all[i].Key < all[j].Key
	})
	snap.ClientsTotal = len(all)
	if len(all) > maxClients {
		all = all[:maxClients]
	}
	snap.Clients = append(snap.Clients, all...)
	return snap
}

func parseCount(s string) (int64, bool) {
	var n int64
	if s == "" {
		return 0, false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0, false
		}
		n = n*10 + int64(r-'0')
	}
	return n, true
}

func percent(part, whole int64) float64 {
	if whole == 0 {
		return 0
	}
	return float64(part) * 100 / float64(whole)
}
