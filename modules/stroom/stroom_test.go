package stroom

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"go-botje/internal/bus"
	"go-botje/internal/conf"
	"go-botje/internal/fetch"
	"go-botje/internal/format"
	"go-botje/internal/irc/cmd"
	"go-botje/internal/module"
	"go-botje/internal/sched"
	"go-botje/internal/storage"
)

var ams = func() *time.Location {
	l, err := time.LoadLocation("Europe/Amsterdam")
	if err != nil {
		panic(err)
	}
	return l
}()

// the live probe of 2026-12-03 09:00, trimmed: two quarters, one null
// price (source outage) and one PT60M fallback hour
const probeBody = `{"currency":"EUR","unit":"kWh","timezone":"Europe/Amsterdam","resolution":"PT15M","resolution_minutes":15,"requested_hours":36,"available_from":"2026-12-03T09:00:00+01:00","available_until":"2026-12-04T00:00:00+01:00","source":"entsoe","prices":[
{"from":"2026-12-03T09:00:00+01:00","till":"2026-12-03T09:15:00+01:00","price":1.08569,"price_excl_markup":1.06451,"market_price":0.78711,"supplier_markup":0.02118},
{"from":"2026-12-03T09:15:00+01:00","till":"2026-12-03T09:30:00+01:00","price":null,"price_excl_markup":null,"market_price":null,"supplier_markup":0.02118},
{"from":"2026-12-03T10:00:00+01:00","till":"2026-12-03T11:00:00+01:00","price":0.898,"price_excl_markup":0.88,"market_price":0.632,"supplier_markup":0.02118}]}`

func TestParseResponse(t *testing.T) {
	qs, err := parseResponse([]byte(probeBody))
	if err != nil {
		t.Fatal(err)
	}
	// 1 quarter + null skipped + hour expanded to 4
	if len(qs) != 5 {
		t.Fatalf("got %d quarters: %+v", len(qs), qs)
	}
	t0 := time.Date(2026, 12, 3, 9, 0, 0, 0, ams).Unix()
	if qs[0].From != t0 || qs[0].Price != 1.08569 || qs[0].Market != 0.78711 {
		t.Fatalf("first quarter = %+v", qs[0])
	}
	for i, q := range qs[1:] {
		want := time.Date(2026, 12, 3, 10, 15*i, 0, 0, ams).Unix()
		if q.From != want || q.Price != 0.898 {
			t.Fatalf("expanded quarter %d = %+v, want from %d", i, q, want)
		}
	}
	if _, err := parseResponse([]byte("<!DOCTYPE html><html>Redirecting")); err == nil {
		t.Fatal("html body parsed as prices")
	}
}

// body renders an API response with quarters starting at start.
func body(start time.Time, prices ...float64) string {
	type entry struct {
		From   string  `json:"from"`
		Till   string  `json:"till"`
		Price  float64 `json:"price"`
		Market float64 `json:"market_price"`
	}
	var es []entry
	for i, p := range prices {
		f := start.Add(time.Duration(i) * 15 * time.Minute)
		es = append(es, entry{f.Format(time.RFC3339), f.Add(15 * time.Minute).Format(time.RFC3339), p, p - 0.3})
	}
	b, _ := json.Marshal(map[string]any{"resolution": "PT15M", "prices": es})
	return string(b)
}

// repeat returns n copies of v.
func repeat(v float64, n int) []float64 {
	out := make([]float64, n)
	for i := range out {
		out[i] = v
	}
	return out
}

func cat(parts ...[]float64) []float64 {
	var out []float64
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

type response struct {
	status int
	body   string
	etag   string
}

type fixture struct {
	m     *Module
	cmds  *cmd.Registry
	cf    *conf.Conf
	sch   *sched.Sched
	saver *storage.Saver
	store storage.Store
	clk   time.Time
	sent  []string
	resp  response
	reqs  []fetch.Options
	// joined answers ctx.InChannel; refuse makes fetch report the url
	// as already in flight (single-flight) without calling back
	joined bool
	refuse bool
}

func at(h, min int) time.Time { return time.Date(2026, 12, 3, h, min, 0, 0, ams) }

func newFixture(t *testing.T, store storage.Store, clk time.Time, resp response, opts ...func(*fixture)) *fixture {
	t.Helper()
	f := &fixture{clk: clk, resp: resp, store: store, joined: true}
	for _, o := range opts {
		o(f)
	}
	f.cmds = cmd.New()
	f.cf = conf.New()
	f.sch = sched.New(func() time.Time { return f.clk })
	f.m = New()
	f.m.Now = func() time.Time { return f.clk }
	f.m.Loc = ams
	f.m.fetch = func(url string, opts fetch.Options, cb func(fetch.Result)) bool {
		// copy: the module reuses nothing, but be safe
		h := map[string]string{}
		for k, v := range opts.Headers {
			h[k] = v
		}
		opts.Headers = h
		if f.refuse {
			return false
		}
		f.reqs = append(f.reqs, opts)
		r := f.resp
		hdr := http.Header{}
		if r.etag != "" {
			hdr.Set("ETag", r.etag)
		}
		if r.status == 0 {
			cb(fetch.Result{URL: url, Err: fmt.Errorf("network down")})
			return true
		}
		cb(fetch.Result{URL: url, Status: r.status, Headers: hdr, Body: []byte(r.body)})
		return true
	}
	f.saver = storage.NewSaver(store, func(fn func()) { fn() }, func(err error) { t.Errorf("saver: %v", err) })
	b := bus.New()
	b.RegisterEvent("IRC_PRIVMSG")
	err := f.m.Load(&module.Context{
		Bus: b, Cmd: f.cmds, Conf: f.cf, Store: store, Sched: f.sch, Saver: f.saver,
		Privmsg:   func(ch, msg string) { f.sent = append(f.sent, ch+"|"+msg) },
		InChannel: func(string) bool { return f.joined },
	})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *fixture) msg(channel, text string) {
	ev := &bus.Event{Name: "IRC_PRIVMSG", Server: "junerules", Channel: channel, Msg: text}
	ev.Sender.Nick = "Bram"
	f.cmds.Handle(ev)
}

func (f *fixture) take() []string {
	s := f.sent
	f.sent = nil
	return s
}

// advance moves the clock in one-minute steps, firing timers like the
// dispatcher would.
func (f *fixture) advance(d time.Duration) {
	end := f.clk.Add(d)
	for f.clk.Before(end) {
		f.clk = f.clk.Add(time.Minute)
		f.sch.RunDue()
	}
}

func alerts(sent []string) []string {
	var out []string
	for _, s := range sent {
		if strings.HasPrefix(s, "#stroom|") {
			out = append(out, s)
		}
	}
	return out
}

// seedHistory writes days of past quarters alternating 0.20/0.30
// (mean 0.25, sd ~0.05) ending at end, as stored day rows.
func seedHistory(t *testing.T, store storage.Store, end time.Time, days int) {
	t.Helper()
	rows := map[string][]quarter{}
	for ts := end.AddDate(0, 0, -days).Unix(); ts < end.Unix(); ts += quarterSec {
		p := 0.20
		if (ts/quarterSec)%2 == 0 {
			p = 0.30
		}
		day := time.Unix(ts, 0).In(ams).Format("2006-01-02")
		rows[day] = append(rows[day], quarter{From: ts, Price: p, Market: p - 0.1})
	}
	for day, qs := range rows {
		if err := store.Put("stroom", "day "+day, qs); err != nil {
			t.Fatal(err)
		}
	}
}

func TestStroomReply(t *testing.T) {
	// 09:00 today through 23:45: 1.09 now, dropping to 0.51 tonight
	prices := cat(repeat(1.09, 4), repeat(0.90, 32), repeat(1.26, 8), repeat(0.51, 16))
	f := newFixture(t, storage.NewMemory(), at(9, 5), response{200, body(at(9, 0), prices...), `"e1"`})
	f.take()
	f.msg("#bvs", "!stroom")
	got := f.take()
	if len(got) != 5 {
		t.Fatalf("want summary + 2 graph rows + axis + stats, got %q", got)
	}
	for _, want := range []string{"nu (09:00-09:15)", "€1,09{/}/kWh", "beurs €0,79",
		"vandaag €0,51 (20:00) tot €1,26 (18:00)", "morgen nog niet bekend"} {
		if !strings.Contains(got[0], want) {
			t.Fatalf("summary missing %q: %q", want, got[0])
		}
	}
	// the unknown morning: "?" on the top row above a thin grey line
	if !strings.HasPrefix(format.Strip(got[1]), "#bvs|"+strings.Repeat("?", 18)) ||
		!strings.HasPrefix(format.Strip(got[2]), "#bvs|"+strings.Repeat("▁", 18)) {
		t.Fatalf("unknown morning not marked: %q", got[1:3])
	}
	if !strings.HasPrefix(got[1], "#bvs|{k}?") || !strings.HasPrefix(got[2], "#bvs|{k}▁") {
		t.Fatalf("unknown not dark grey: %q", got[1:3])
	}
	if !strings.Contains(got[1], "▇") && !strings.Contains(got[1], "█") || !strings.HasSuffix(got[1], "€1,26") {
		t.Fatalf("graph top row = %q", got[1])
	}
	if !strings.HasSuffix(got[2], "€0,51") {
		t.Fatalf("graph bottom row = %q", got[2])
	}
	// the graph spans the whole day: 00:00-09:00 unknown (grey ?), then
	// the data; 24h = 96 quarters is too wide for 80 columns, 48 half
	// hours fit. Now (09:05) is bar 18
	if got[3] != "#bvs|{c}00          06    ^     12          18{/} per half uur" {
		t.Fatalf("axis = %q", got[3])
	}
	if !strings.Contains(got[4], "Nog 7 dag(en) meten") {
		t.Fatalf("warmup line = %q", got[4])
	}
	if len(f.reqs) != 1 {
		t.Fatalf("warm cache must not refetch, %d requests", len(f.reqs))
	}
}

func TestStroomColdCacheAndFailure(t *testing.T) {
	// the documented 422 is really a 302 to an html page
	f := newFixture(t, storage.NewMemory(), at(9, 5), response{302, "<html>Redirecting</html>", ""})
	if r := f.reqs[0]; !r.NoRedirect || r.Headers["Accept"] != "application/json" {
		t.Fatalf("request opts = %+v", r)
	}
	f.msg("#bvs", "!stroom")
	got := f.take()
	if len(got) != 1 || !strings.Contains(got[0], "Geen stroomprijzen") {
		t.Fatalf("got %q", got)
	}
	// the API comes back: the next !stroom fetches and answers
	f.resp = response{200, body(at(9, 0), 0.3, 0.3), ""}
	f.msg("#bvs", "!stroom")
	if got := f.take(); len(got) < 2 || !strings.Contains(got[0], "€0,30") {
		t.Fatalf("got %q", got)
	}
}

func TestETagAndOutageKeepData(t *testing.T) {
	f := newFixture(t, storage.NewMemory(), at(9, 5), response{200, body(at(9, 0), repeat(0.4, 8)...), `"e1"`})
	f.resp = response{304, "", ""}
	f.advance(15 * time.Minute) // next quarter poll
	if len(f.reqs) != 2 || f.reqs[1].Headers["If-None-Match"] != `"e1"` {
		t.Fatalf("requests = %+v", f.reqs)
	}
	f.resp = response{500, "boom", ""}
	f.advance(15 * time.Minute)
	f.resp = response{}
	f.advance(15 * time.Minute)
	f.msg("#bvs", "!stroom")
	if got := f.take(); len(got) < 2 || !strings.Contains(got[0], "€0,40") {
		t.Fatalf("lost data on 304/500/network error: %q", got)
	}
}

func TestNegativeLifecycle(t *testing.T) {
	// negative 13:00-14:00, no history needed for this kind
	prices := cat(repeat(0.2, 16), repeat(-0.03, 2), repeat(-0.05, 2), repeat(0.2, 8))
	f := newFixture(t, storage.NewMemory(), at(9, 5), response{200, body(at(9, 0), prices...), ""})
	got := alerts(f.take())
	if len(got) != 1 || !strings.Contains(got[0], "Negatieve stroomprijs{/} vandaag 13:00-14:00") ||
		!strings.Contains(got[0], "-€0,05{/}/kWh om 13:30") {
		t.Fatalf("announce = %q", got)
	}
	f.advance(2*time.Hour + 50*time.Minute) // 11:55, polls keep returning it
	if got := alerts(f.take()); len(got) != 0 {
		t.Fatalf("re-announced or early warning: %q", got)
	}
	f.advance(5 * time.Minute) // 12:00
	if got := alerts(f.take()); len(got) != 1 || !strings.Contains(got[0], "Over 60 minuten") {
		t.Fatalf("warning = %q", got)
	}
	f.advance(2*time.Hour + 10*time.Minute) // 14:10
	if got := alerts(f.take()); len(got) != 1 || !strings.Contains(got[0], "kost weer geld: nu €0,20") {
		t.Fatalf("end = %q", got)
	}
	f.advance(3 * time.Hour)
	if got := alerts(f.take()); len(got) != 0 {
		t.Fatalf("extra alerts: %q", got)
	}
}

func TestHighNeedsWarmup(t *testing.T) {
	// 16:45 is a shoulder (z ~2.2): below the 3 sigma seed, above the
	// sigma-1 hysteresis, so the block starts there
	prices := cat(repeat(0.25, 31), []float64{0.36}, repeat(1.20, 8), repeat(0.25, 8)) // 17:00-19:00
	short := storage.NewMemory()
	seedHistory(t, short, at(9, 0), 2) // a real sd, but only 2 days
	f := newFixture(t, short, at(9, 5), response{200, body(at(9, 0), prices...), ""})
	if got := alerts(f.take()); len(got) != 0 {
		t.Fatalf("alert during warmup: %q", got)
	}

	store := storage.NewMemory()
	seedHistory(t, store, at(9, 0), 8)
	f = newFixture(t, store, at(9, 5), response{200, body(at(9, 0), prices...), ""})
	got := alerts(f.take())
	if len(got) != 1 || !strings.Contains(got[0], "Dure stroom{/} vandaag 16:45-19:00") ||
		!strings.Contains(got[0], "€1,20{/}/kWh om 17:00") || !strings.Contains(got[0], "30d gem €0,25") ||
		!strings.Contains(got[0], "duurder dan alles") {
		t.Fatalf("announce = %q", got)
	}
	f.msg("#bvs", "!stroom")
	reply := f.take()
	if !strings.HasPrefix(reply[len(reply)-1], "#bvs|30 dagen: gem €0,25") {
		t.Fatalf("stats line = %q", reply[len(reply)-1])
	}
}

func TestFindBlocksHysteresisAndMerge(t *testing.T) {
	mk := func(ps ...float64) []quarter {
		var qs []quarter
		for i, p := range ps {
			qs = append(qs, quarter{From: int64(i) * quarterSec, Price: p})
		}
		return qs
	}
	seed := func(q quarter) bool { return q.Price >= 3 }
	keep := func(q quarter) bool { return q.Price >= 2 }
	// 2.5 shoulders join the block (hysteresis), 1 ends it; a single
	// quarter dip (gap 15min) merges, a long gap does not
	qs := mk(1, 2.5, 3, 4, 2.5, 1, 3, 1, 1, 1, 3)
	bs := findBlocks(qs, seed, keep, kindHigh, true)
	if len(bs) != 2 {
		t.Fatalf("blocks = %+v", bs)
	}
	if bs[0].Start != 1*quarterSec || bs[0].End != 7*quarterSec || bs[0].Peak != 4 || bs[0].PeakAt != 3*quarterSec {
		t.Fatalf("first = %+v", bs[0])
	}
	if bs[1].Start != 10*quarterSec {
		t.Fatalf("second = %+v", bs[1])
	}
	// shoulders alone never start a block
	if bs := findBlocks(mk(2.5, 2.5, 1), seed, keep, kindHigh, true); len(bs) != 0 {
		t.Fatalf("shoulder-only block: %+v", bs)
	}
	// a hole in the data breaks contiguity
	qs = []quarter{{From: 0, Price: 3}, {From: 5 * quarterSec, Price: 3}}
	if bs := findBlocks(qs, seed, keep, kindHigh, true); len(bs) != 2 {
		t.Fatalf("hole bridged: %+v", bs)
	}
}

func TestCloseBlockSkipsWarning(t *testing.T) {
	// negative from 09:30: announce at 09:05 is already the warning
	prices := cat(repeat(0.2, 2), repeat(-0.1, 4), repeat(0.2, 8))
	f := newFixture(t, storage.NewMemory(), at(9, 5), response{200, body(at(9, 0), prices...), ""})
	if got := alerts(f.take()); len(got) != 1 {
		t.Fatalf("announce = %q", got)
	}
	f.advance(40 * time.Minute)
	if got := alerts(f.take()); len(got) != 0 {
		t.Fatalf("double warning: %q", got)
	}
}

func TestOngoingBlockSaysNu(t *testing.T) {
	prices := cat(repeat(-0.1, 4), repeat(0.2, 4))
	f := newFixture(t, storage.NewMemory(), at(9, 5), response{200, body(at(9, 0), prices...), ""})
	if got := alerts(f.take()); len(got) != 1 || !strings.Contains(got[0], "nu tot 10:00") {
		t.Fatalf("announce = %q", got)
	}
}

func TestNewBlockAfterEndedOne(t *testing.T) {
	// negative 09:00-09:30 ends; a revised list then shows a new one
	// from 09:45, inside the merge gap of the old block: still news
	f := newFixture(t, storage.NewMemory(), at(9, 5), response{200, body(at(9, 0), cat(repeat(-0.1, 2), repeat(0.2, 6))...), ""})
	f.advance(30 * time.Minute)
	if got := alerts(f.take()); len(got) != 2 || !strings.Contains(got[1], "kost weer geld") {
		t.Fatalf("announce+end = %q", got)
	}
	f.resp = response{200, body(at(9, 0), cat(repeat(-0.1, 2), repeat(0.2, 1), repeat(-0.2, 2), repeat(0.2, 4))...), ""}
	f.advance(15 * time.Minute) // poll at 09:45:30
	if got := alerts(f.take()); len(got) != 1 || !strings.Contains(got[0], "Negatieve stroomprijs") {
		t.Fatalf("new block swallowed: %q", got)
	}
}

func TestDataStopsEndsSilently(t *testing.T) {
	// negative until the end of the known data: nothing says prices went
	// up, so no end message, just closed after an hour
	prices := cat(repeat(0.2, 4), repeat(-0.1, 4))
	f := newFixture(t, storage.NewMemory(), at(9, 5), response{200, body(at(9, 0), prices...), ""})
	f.take()
	f.advance(4 * time.Hour)
	if got := alerts(f.take()); len(got) != 0 {
		t.Fatalf("claimed an end without data: %q", got)
	}
	if !f.m.blocks[0].Ended {
		t.Fatal("stale block never closed")
	}
}

func TestExtendAcrossMidnightNoReannounce(t *testing.T) {
	// negative 23:00-24:00 known; tomorrow's data extends it to 01:00
	start := at(22, 0)
	f := newFixture(t, storage.NewMemory(), at(13, 0), response{200, body(start, cat(repeat(0.2, 4), repeat(-0.1, 4))...), ""})
	if got := alerts(f.take()); len(got) != 1 {
		t.Fatalf("announce = %q", got)
	}
	f.resp = response{200, body(start, cat(repeat(0.2, 4), repeat(-0.1, 8), repeat(0.2, 4))...), ""}
	f.advance(16 * time.Minute) // the poll lands at 13:15:30
	if got := alerts(f.take()); len(got) != 0 {
		t.Fatalf("re-announced: %q", got)
	}
	if end := f.m.blocks[0].End; end != at(22, 0).Add(3*time.Hour).Unix() {
		t.Fatalf("end not extended: %s", time.Unix(end, 0).In(ams))
	}
}

func TestRestartKeepsState(t *testing.T) {
	store := storage.NewMemory()
	prices := cat(repeat(0.2, 16), repeat(-0.1, 4), repeat(0.2, 8))
	f := newFixture(t, store, at(9, 5), response{200, body(at(9, 0), prices...), ""})
	if got := alerts(f.take()); len(got) != 1 {
		t.Fatalf("announce = %q", got)
	}
	if err := f.saver.FlushSync(); err != nil {
		t.Fatal(err)
	}
	// restart with the API down: prices come from storage, no re-announce
	g := newFixture(t, store, at(9, 10), response{})
	if got := alerts(g.take()); len(got) != 0 {
		t.Fatalf("re-announced after restart: %q", got)
	}
	g.msg("#bvs", "!stroom")
	if got := g.take(); len(got) < 2 || !strings.Contains(got[0], "€0,20") {
		t.Fatalf("no stored prices after restart: %q", got)
	}
	g.advance(3 * time.Hour) // warning still pending, fires at 12:00
	if got := alerts(g.take()); len(got) != 1 || !strings.Contains(got[0], "Over 60 minuten") {
		t.Fatalf("warning after restart = %q", got)
	}
}

func TestPruneOldDays(t *testing.T) {
	store := storage.NewMemory()
	old := quarter{From: at(0, 0).AddDate(0, 0, -100).Unix(), Price: 1}
	if err := store.Put("stroom", "day 2026-08-25", []quarter{old}); err != nil {
		t.Fatal(err)
	}
	seedHistory(t, store, at(9, 0), 2)
	f := newFixture(t, store, at(9, 5), response{})
	if _, ok := f.m.prices[old.From]; ok {
		t.Fatal("old quarter kept in RAM")
	}
	names, _ := store.Names("stroom")
	for _, n := range names {
		if n == "day 2026-08-25" {
			t.Fatal("old day row not deleted")
		}
	}
	if len(names) < 2 {
		t.Fatalf("recent rows deleted too: %v", names)
	}
}

func TestEuro(t *testing.T) {
	for v, want := range map[float64]string{1.08569: "€1,09", -0.034: "-€0,03", 0: "€0,00", -0.004: "€0,00"} {
		if got := euro(v); got != want {
			t.Fatalf("euro(%v) = %q, want %q", v, got, want)
		}
	}
}

func notJoined(f *fixture) { f.joined = false }

func TestAlertWaitsUntilJoined(t *testing.T) {
	// the first poll lands before the bot is in #stroom: the core would
	// drop the announce, so it must stay pending, not be marked sent
	prices := cat(repeat(0.2, 16), repeat(-0.1, 4), repeat(0.2, 8))
	f := newFixture(t, storage.NewMemory(), at(9, 5), response{200, body(at(9, 0), prices...), ""}, notJoined)
	if got := f.take(); len(got) != 0 {
		t.Fatalf("sent while not joined: %q", got)
	}
	f.advance(time.Minute)
	f.joined = true
	f.advance(time.Minute)
	if got := alerts(f.take()); len(got) != 1 || !strings.Contains(got[0], "Negatieve stroomprijs") {
		t.Fatalf("pending announce = %q", got)
	}
}

func TestMissedWarningAndEndStaySilent(t *testing.T) {
	// not joined from announce until after the block: no stale warning
	// once it started, no late end; announce still goes out while the
	// block runs
	prices := cat(repeat(0.2, 16), repeat(-0.1, 4), repeat(0.9, 28))
	f := newFixture(t, storage.NewMemory(), at(9, 5), response{200, body(at(9, 0), prices...), ""})
	f.take()
	f.joined = false
	f.advance(4*time.Hour + 10*time.Minute) // 13:15, block running
	f.joined = true
	f.advance(time.Minute)
	if got := alerts(f.take()); len(got) != 0 {
		t.Fatalf("stale warning: %q", got)
	}
	f.joined = false
	f.advance(time.Hour) // 14:16: end due but unreachable
	f.joined = true
	f.advance(15 * time.Minute) // past endGrace
	if got := alerts(f.take()); len(got) != 0 {
		t.Fatalf("late end: %q", got)
	}
	if !f.m.blocks[0].Ended {
		t.Fatal("block never closed")
	}
}

func TestLateEndAfterDowntime(t *testing.T) {
	// block ended 14:00 while the bot was down; back at 20:00 it must not
	// post "kost weer geld: nu" with the 14:00 price
	store := storage.NewMemory()
	prices := cat(repeat(0.2, 16), repeat(-0.1, 4), repeat(0.9, 28))
	f := newFixture(t, store, at(9, 5), response{200, body(at(9, 0), prices...), ""})
	f.take()
	if err := f.saver.FlushSync(); err != nil {
		t.Fatal(err)
	}
	g := newFixture(t, store, at(20, 0), response{})
	g.advance(2 * time.Minute)
	if got := alerts(g.take()); len(got) != 0 {
		t.Fatalf("late end after downtime: %q", got)
	}
}

func TestFetchRefusedDoesNotFreeze(t *testing.T) {
	f := newFixture(t, storage.NewMemory(), at(9, 5), response{200, body(at(9, 0), 0.3, 0.3), ""},
		func(f *fixture) { f.refuse = true })
	f.msg("#bvs", "!stroom")
	if got := f.take(); len(got) != 1 || !strings.Contains(got[0], "Geen stroomprijzen") {
		t.Fatalf("waiter unanswered: %q", got)
	}
	f.refuse = false
	f.advance(16 * time.Minute)
	if len(f.reqs) == 0 {
		t.Fatal("polling froze after one refused fetch")
	}
}

func TestTickAlignedWarning(t *testing.T) {
	// loaded at :37 seconds: the warning still says 60, not 59
	prices := cat(repeat(0.2, 16), repeat(-0.1, 4), repeat(0.2, 8))
	f := newFixture(t, storage.NewMemory(), at(9, 5).Add(37*time.Second), response{200, body(at(9, 0), prices...), ""})
	f.take()
	// one-second steps: the minute-stepping advance would hide the drift
	for end := at(12, 1); f.clk.Before(end); {
		f.clk = f.clk.Add(time.Second)
		f.sch.RunDue()
	}
	if got := alerts(f.take()); len(got) != 1 || !strings.Contains(got[0], "Over 60 minuten") {
		t.Fatalf("warning = %q", got)
	}
}

func TestOngoingBlockNoChurn(t *testing.T) {
	// peak in the past, later polls see a lower peak: nothing to save
	prices := cat(repeat(-0.3, 2), repeat(-0.1, 4), repeat(0.2, 8))
	f := newFixture(t, storage.NewMemory(), at(9, 5), response{200, body(at(9, 0), prices...), ""})
	f.take()
	f.clk = at(9, 35)
	if err := f.saver.FlushSync(); err != nil {
		t.Fatal(err)
	}
	f.m.detect()
	if n := f.saver.Dirty(); n != 0 {
		t.Fatalf("alerts re-marked dirty without a change (%d dirty)", n)
	}
	if f.m.blocks[0].Peak != -0.3 {
		t.Fatalf("past peak lost: %+v", f.m.blocks[0])
	}
}

func TestWarmupNeverNegative(t *testing.T) {
	store := storage.NewMemory()
	rows := map[string][]quarter{}
	for ts := at(9, 0).AddDate(0, 0, -8).Unix(); ts < at(9, 0).Unix(); ts += quarterSec {
		day := time.Unix(ts, 0).In(ams).Format("2006-01-02")
		rows[day] = append(rows[day], quarter{From: ts, Price: 0.25}) // zero spread
	}
	for d, qs := range rows {
		_ = store.Put("stroom", "day "+d, qs)
	}
	f := newFixture(t, store, at(9, 5), response{200, body(at(9, 0), 0.25, 0.25), ""})
	f.msg("#bvs", "!stroom")
	got := f.take()
	if !strings.Contains(got[len(got)-1], "Nog 1 dag") {
		t.Fatalf("warmup line = %q", got[len(got)-1])
	}
}

func TestGraphCarriesGapAndMidnightLabel(t *testing.T) {
	// 22:00-23:00 known, 23:00 hour null (outage), 00:00-02:00 known:
	// the null hour is a grey "?" gap, and the graph goes on after it
	prices := cat(repeat(0.3, 4), repeat(0.5, 8))
	b := body(at(22, 0), prices...)
	var r map[string]any
	_ = json.Unmarshal([]byte(b), &r)
	ps := r["prices"].([]any)
	gap := body(at(22, 0).Add(2*time.Hour), repeat(0.5, 8)...)
	var r2 map[string]any
	_ = json.Unmarshal([]byte(gap), &r2)
	r["prices"] = append(ps[:4], r2["prices"].([]any)...)
	full, _ := json.Marshal(r)
	f := newFixture(t, storage.NewMemory(), at(22, 10), response{200, string(full), ""})
	f.msg("#bvs", "!stroom")
	got := f.take()
	bars := format.Strip(strings.SplitN(strings.TrimPrefix(got[2], "#bvs|"), " ", 2)[0])
	// 00:00 today to 02:00 tomorrow = 26h = 52 half hours
	top := format.Strip(strings.SplitN(strings.TrimPrefix(got[1], "#bvs|"), " €", 2)[0])
	if n := len([]rune(bars)); n != 52 || !strings.HasSuffix(bars, "▁▁▁▁████") || !strings.HasSuffix(top, "  ??████") {
		t.Fatalf("graph = %d bars\n%q\n%q", n, top, bars)
	}
}

func TestUnreachableWholeBlockStaysSilent(t *testing.T) {
	// never in #stroom while the block ran: joining afterwards must not
	// announce a block that is already over
	prices := cat(repeat(0.2, 2), repeat(-0.1, 2), repeat(0.9, 8))
	f := newFixture(t, storage.NewMemory(), at(9, 5), response{200, body(at(9, 0), prices...), ""}, notJoined)
	f.advance(30 * time.Minute) // 09:35, block 09:30-10:00... still on
	f.advance(30 * time.Minute) // 10:05, over
	f.joined = true
	f.advance(2 * time.Minute)
	if got := alerts(f.take()); len(got) != 0 {
		t.Fatalf("announced a finished block: %q", got)
	}
}

func TestGraphColorsByLevel(t *testing.T) {
	// warmup: bands from the window itself. 1.26 is expensive for this
	// day (yellow), 0.51 cheap (green); never the ticker's rise/fall {r}
	prices := cat(repeat(0.90, 36), repeat(1.26, 8), repeat(0.51, 16))
	f := newFixture(t, storage.NewMemory(), at(9, 5), response{200, body(at(9, 0), prices...), ""})
	f.msg("#bvs", "!stroom")
	got := f.take()
	top := got[1] + got[2]
	if !strings.Contains(top, "{y}") || !strings.Contains(top, "{g}") || strings.Contains(top, "{r}") {
		t.Fatalf("graph colors = %q", got[1:3])
	}
	// with a 30d baseline (mean 0.25 sd 0.05) the 1.26 hours are alert
	// level red and the whole day is far from green
	store := storage.NewMemory()
	seedHistory(t, store, at(9, 0), 8)
	f = newFixture(t, store, at(9, 5), response{200, body(at(9, 0), prices...), ""})
	f.take()
	f.msg("#bvs", "!stroom")
	got = f.take()
	top = got[1] + got[2]
	if !strings.Contains(top, "{R}") || strings.Contains(top, "{g}") {
		t.Fatalf("baseline graph colors = %q", got[1:3])
	}
}

// tomorrowBody covers 13:00 today through the end of tomorrow; hour
// 18 of tomorrow gets peak, everything else 0.25.
func tomorrowBody(peak float64, quarters int) string {
	ps := repeat(0.25, 11*4+24*4)
	ps[11*4+18*4], ps[11*4+18*4+1], ps[11*4+18*4+2], ps[11*4+18*4+3] = peak, peak, peak, peak
	return body(at(13, 0), ps[:quarters]...)
}

func digests(sent []string) []string {
	var out []string
	for _, s := range alerts(sent) {
		if strings.Contains(s, "📊") {
			out = append(out, s)
		}
	}
	return out
}

func TestDigestOnWeirdTomorrow(t *testing.T) {
	store := storage.NewMemory()
	seedHistory(t, store, at(13, 0), 8) // mean 0.25, sd 0.05
	// hour 18 at 0.37: z 2.4, past the 2 sigma digest, below the 3
	// sigma duur alert
	f := newFixture(t, store, at(13, 5), response{200, tomorrowBody(0.37, 140), ""})
	sent := f.take()
	d := digests(sent)
	if len(d) != 1 || !strings.Contains(d[0], "Morgen (vr 4 dec) {R}dure uren{/}") ||
		!strings.Contains(d[0], "hoogst €0,37 om 18:00") || !strings.Contains(d[0], "30d €0,25") {
		t.Fatalf("digest = %q (all: %q)", d, sent)
	}
	// header + 2 graph rows + axis, 24 bars from 00
	if n := len(alerts(sent)); n != 4 {
		t.Fatalf("want 4 digest lines, got %q", alerts(sent))
	}
	if !strings.HasPrefix(alerts(sent)[3], "#stroom|{c}00          06          12          18{/} per half uur") {
		t.Fatalf("axis = %q", alerts(sent)[3])
	}
	f.advance(time.Hour) // more polls: once per day
	if got := alerts(f.take()); len(got) != 0 {
		t.Fatalf("digest repeated: %q", got)
	}
	if err := f.saver.FlushSync(); err != nil {
		t.Fatal(err)
	}
	g := newFixture(t, store, at(14, 30), response{200, tomorrowBody(0.37, 140), ""})
	if got := alerts(g.take()); len(got) != 0 {
		t.Fatalf("digest repeated after restart: %q", got)
	}
}

func TestDigestCheapTomorrow(t *testing.T) {
	store := storage.NewMemory()
	seedHistory(t, store, at(13, 0), 8)
	f := newFixture(t, store, at(13, 5), response{200, tomorrowBody(0.12, 140), ""}) // z -2.6
	if d := digests(f.take()); len(d) != 1 || !strings.Contains(d[0], "{g}goedkope uren{/}") ||
		!strings.Contains(d[0], "laagst €0,12 om 18:00") {
		t.Fatalf("digest = %q", d)
	}
}

func TestNoDigestWhenNormalIncompleteOrWarmup(t *testing.T) {
	store := storage.NewMemory()
	seedHistory(t, store, at(13, 0), 8)
	// normal day (z 1.6): nothing
	f := newFixture(t, store, at(13, 5), response{200, tomorrowBody(0.33, 140), ""})
	if got := alerts(f.take()); len(got) != 0 {
		t.Fatalf("digest on a normal day: %q", got)
	}
	// tomorrow only up to 20:00: wait for the rest
	store = storage.NewMemory()
	seedHistory(t, store, at(13, 0), 8)
	f = newFixture(t, store, at(13, 5), response{200, tomorrowBody(0.37, 11*4+20*4), ""})
	if got := alerts(f.take()); len(got) != 0 {
		t.Fatalf("digest on partial data: %q", got)
	}
	f.resp = response{200, tomorrowBody(0.37, 140), ""}
	f.advance(16 * time.Minute)
	if d := digests(f.take()); len(d) != 1 {
		t.Fatalf("digest after completion = %q", d)
	}
	// warmup: 2 days of history has a real sd but is no baseline yet
	short := storage.NewMemory()
	seedHistory(t, short, at(13, 0), 2)
	f = newFixture(t, short, at(13, 5), response{200, tomorrowBody(0.9, 140), ""})
	if got := digests(f.take()); len(got) != 0 {
		t.Fatalf("digest during warmup: %q", got)
	}
}

func TestDigestWaitsUntilJoined(t *testing.T) {
	store := storage.NewMemory()
	seedHistory(t, store, at(13, 0), 8)
	f := newFixture(t, store, at(13, 5), response{200, tomorrowBody(0.37, 140), ""}, notJoined)
	f.advance(2 * time.Minute)
	f.joined = true
	f.advance(time.Minute)
	if d := digests(f.take()); len(d) != 1 {
		t.Fatalf("pending digest = %q", d)
	}
}

func TestDigestJudgedOncePerDay(t *testing.T) {
	// tomorrow judged normal when published; a later revision does not
	// reopen the question (one decision per day, no 23:00 surprise post)
	store := storage.NewMemory()
	seedHistory(t, store, at(13, 0), 8)
	f := newFixture(t, store, at(13, 5), response{200, tomorrowBody(0.33, 140), ""})
	f.take()
	f.resp = response{200, tomorrowBody(0.37, 140), ""}
	f.advance(16 * time.Minute)
	if got := digests(f.take()); len(got) != 0 {
		t.Fatalf("re-judged tomorrow: %q", got)
	}
}

// storeDay writes stored quarters at price p from from until to.
func storeDay(t *testing.T, store storage.Store, from, to time.Time, p float64) {
	t.Helper()
	rows := map[string][]quarter{}
	for ts := from.Unix(); ts < to.Unix(); ts += quarterSec {
		day := time.Unix(ts, 0).In(ams).Format("2006-01-02")
		rows[day] = append(rows[day], quarter{From: ts, Price: p})
	}
	for d, qs := range rows {
		if err := store.Put("stroom", "day "+d, qs); err != nil {
			t.Fatal(err)
		}
	}
}

func TestGraphWholeDayWithNowMarker(t *testing.T) {
	// the morning was stored by earlier polls; the API only returns
	// from now. The graph covers the whole day, not just what is left
	store := storage.NewMemory()
	storeDay(t, store, at(0, 0), at(15, 0), 0.3)
	f := newFixture(t, store, at(15, 5), response{200, body(at(15, 0), repeat(0.6, 36)...), ""})
	f.msg("#bvs", "!stroom")
	got := f.take()
	bars := format.Strip(strings.SplitN(strings.TrimPrefix(got[2], "#bvs|"), " ", 2)[0])
	if n := len([]rune(bars)); n != 48 {
		t.Fatalf("whole day = %d half-hour bars, want 48: %q", n, got[1:3])
	}
	// labels at 00/06/12/18 (bars 0/12/24/36), now 15:05 = bar 30
	want := "#bvs|{c}00          06          12    ^     18{/} per half uur"
	if got[3] != want {
		t.Fatalf("axis =\n%q\nwant\n%q", got[3], want)
	}
}

func TestGraphTodayAndTomorrow(t *testing.T) {
	// 48h known: half hours would be 96 bars, over 80 columns; 64
	// three-quarter bars fit
	store := storage.NewMemory()
	storeDay(t, store, at(0, 0), at(14, 0), 0.3)
	f := newFixture(t, store, at(14, 5), response{200, body(at(14, 0), repeat(0.5, 34*4)...), ""})
	f.msg("#bvs", "!stroom")
	got := f.take()
	bars := format.Strip(strings.SplitN(strings.TrimPrefix(got[2], "#bvs|"), " ", 2)[0])
	if n := len([]rune(bars)); n != 64 {
		t.Fatalf("two days = %d bars, want 64: %q", n, got[1:3])
	}
	// labels every 8 bars (6h / 45min), now 14:05 = bar 18 (13:30-14:15)
	if !strings.HasSuffix(got[3], "{/} per 3 kwartier") || !strings.Contains(got[3], "      12^     18      00") {
		t.Fatalf("axis = %q", got[3])
	}
}

func TestGraphWidthConf(t *testing.T) {
	// a wider screen gets quarters for the whole day: 96 bars + label
	store := storage.NewMemory()
	storeDay(t, store, at(0, 0), at(15, 0), 0.3)
	f := newFixture(t, store, at(15, 5), response{200, body(at(15, 0), repeat(0.6, 36)...), ""})
	if err := f.cf.Set("stroom_graph_width", "110"); err != nil {
		t.Fatal(err)
	}
	f.msg("#bvs", "!stroom")
	got := f.take()
	bars := format.Strip(strings.SplitN(strings.TrimPrefix(got[2], "#bvs|"), " ", 2)[0])
	if n := len([]rune(bars)); n != 96 || !strings.HasSuffix(got[3], "{/} per kwartier") {
		t.Fatalf("width 110 = %d bars, axis %q", n, got[3])
	}
	// every row of the default stays within 80 columns
	f.cf.Set("stroom_graph_width", "80")
	f.msg("#bvs", "!stroom")
	for _, l := range f.take()[1:4] {
		if n := utf8.RuneCountInString(format.Strip(strings.TrimPrefix(l, "#bvs|"))); n > 80 {
			t.Fatalf("row is %d columns: %q", n, l)
		}
	}
}

func TestStroomWidthArgument(t *testing.T) {
	store := storage.NewMemory()
	storeDay(t, store, at(0, 0), at(15, 0), 0.3)
	f := newFixture(t, store, at(15, 5), response{200, body(at(15, 0), repeat(0.6, 36)...), ""})
	barsOf := func(got []string) int {
		return len([]rune(format.Strip(strings.SplitN(strings.TrimPrefix(got[2], "#bvs|"), " ", 2)[0])))
	}
	f.msg("#bvs", "!stroom 120") // quarters fit a full day
	if got := f.take(); barsOf(got) != 96 {
		t.Fatalf("!stroom 120 = %d bars", barsOf(got))
	}
	f.msg("#bvs", "!stroom") // conf default again
	if got := f.take(); barsOf(got) != 48 {
		t.Fatalf("!stroom = %d bars", barsOf(got))
	}
	f.msg("#bvs", "!stroom 100") // 96 bars fit, 96 + " €0,60" does not
	if got := f.take(); barsOf(got) != 48 {
		t.Fatalf("!stroom 100 = %d bars", barsOf(got))
	}
	f.msg("#bvs", "!stroom 5") // nothing fits: hours
	if got := f.take(); barsOf(got) != 24 {
		t.Fatalf("!stroom 5 = %d bars", barsOf(got))
	}
	f.msg("#bvs", "!stroom banaan") // ignored
	if got := f.take(); barsOf(got) != 48 {
		t.Fatalf("!stroom banaan = %d bars", barsOf(got))
	}
}

func TestWideGraphStaysUnderLineLimit(t *testing.T) {
	// 48h of alternating cheap/expensive quarters: every bar changes
	// color, the worst case for wire bytes. Asking for 400 columns must
	// still give rows the core will not split
	store := storage.NewMemory()
	seedHistory(t, store, at(0, 0), 8)
	var ps []float64
	for i := 0; i < 34*4; i++ {
		ps = append(ps, []float64{0.1, 0.5}[i%2])
	}
	f := newFixture(t, store, at(14, 5), response{200, body(at(14, 0), ps...), ""})
	f.take()
	f.msg("#bvs", "!stroom 400")
	got := f.take()
	for _, l := range got[1:3] {
		row := strings.TrimPrefix(l, "#bvs|")
		if len(row) > maxRowBytes || len(format.ToIRC(row)) > maxRowBytes {
			t.Fatalf("row is %d bytes tagged, %d on the wire", len(row), len(format.ToIRC(row)))
		}
	}
	if n := len([]rune(format.Strip(strings.SplitN(strings.TrimPrefix(got[2], "#bvs|"), " ", 2)[0]))); n < 48 {
		t.Fatalf("byte guard collapsed the graph to %d bars", n)
	}
}

func TestDigestUnknownHour(t *testing.T) {
	// tomorrow's 00:00 hour is null at the source: the digest must judge
	// the hours it has, not choke on the unknown one
	store := storage.NewMemory()
	seedHistory(t, store, at(13, 0), 8)
	ps := repeat(0.25, 11*4+24*4)
	for i := 11 * 4; i < 12*4; i++ {
		ps[i] = math.NaN()
	}
	ps[11*4+18*4], ps[11*4+18*4+1], ps[11*4+18*4+2], ps[11*4+18*4+3] = 0.37, 0.37, 0.37, 0.37
	var es []map[string]any
	for i, p := range ps {
		from := at(13, 0).Add(time.Duration(i) * 15 * time.Minute)
		e := map[string]any{"from": from.Format(time.RFC3339), "till": from.Add(15 * time.Minute).Format(time.RFC3339), "price": nil}
		if !math.IsNaN(p) {
			e["price"] = p
		}
		es = append(es, e)
	}
	b, _ := json.Marshal(map[string]any{"prices": es})
	f := newFixture(t, store, at(13, 5), response{200, string(b), ""})
	if d := digests(f.take()); len(d) != 1 || !strings.Contains(d[0], "hoogst €0,37 om 18:00") {
		t.Fatalf("digest = %q", d)
	}
}

func TestAxisSuffixDroppedWhenFull(t *testing.T) {
	// 00:00-18:15 = 73 quarters + label fits 80, but the axis ends with
	// the 18 label at column 74: "per kwartier" would push it to 87
	store := storage.NewMemory()
	storeDay(t, store, at(0, 0), at(18, 15), 0.3)
	f := newFixture(t, store, at(18, 5), response{}) // API down, stored data only
	f.msg("#bvs", "!stroom")
	got := f.take()
	if !strings.HasSuffix(got[3], "18{/}") {
		t.Fatalf("axis = %q", got[3])
	}
}

func TestStroomWidthHostileInput(t *testing.T) {
	// a full known day (00:00-24:00): hours = 24 bars, half hours = 48
	// (the 80 default), quarters = 96. Every reply must be the normal 5
	// lines with every graph row under the IRC line limit
	store := storage.NewMemory()
	storeDay(t, store, at(0, 0), at(15, 0), 0.3)
	f := newFixture(t, store, at(15, 5), response{200, body(at(15, 0), repeat(0.6, 36)...), ""})
	for _, tc := range []struct {
		arg  string
		bars int
	}{
		{"-5", 24}, {"-9223372036854775808", 24}, {"0", 24}, // nothing fits: hours
		{"9223372036854775807", 96}, {"1000000", 96}, // no upper bound needed: bytes cap it
		{"+120", 96}, {"  120  ", 96}, // Atoi-valid spellings
		{"99999999999999999999999", 48},                          // overflows int: ignored
		{"120abc", 48}, {"1_000", 48}, {"0x80", 48}, {"1e3", 48}, // not base-10 ints: ignored
		{"１２０", 48}, {"١٢٠", 48}, // unicode digits: ignored
		{"💩", 48}, {"\x00\x01\x02", 48}, {"\xff\xfe", 48}, // binary and invalid utf-8
		{"120 extra", 48}, {strings.Repeat("9", 5000), 48},
		{"{R}", 48}, {"%s%n", 48},
	} {
		f.msg("#bvs", "!stroom "+tc.arg)
		got := f.take()
		if len(got) != 5 {
			t.Fatalf("%q: %d lines: %q", tc.arg, len(got), got)
		}
		bars := len([]rune(format.Strip(strings.SplitN(strings.TrimPrefix(got[2], "#bvs|"), " ", 2)[0])))
		if bars != tc.bars {
			t.Fatalf("%q: %d bars, want %d", tc.arg, bars, tc.bars)
		}
		for _, l := range got[1:4] {
			row := strings.TrimPrefix(l, "#bvs|")
			if len(row) > maxRowBytes || len(format.ToIRC(row)) > maxRowBytes {
				t.Fatalf("%q: row of %d bytes", tc.arg, len(format.ToIRC(row)))
			}
		}
	}
}
