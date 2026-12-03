// Package stroom shows Dutch dynamic electricity prices (!stroom) and
// warns a channel about unusually expensive or negative blocks. Not a
// port: the Perl never had it. Bram's request, 2026-12-03.
//
// # Source
//
// https://www.dynamisch-tarief.nl/stroomprijs/api, a free hobby API on
// top of ENTSO-E day-ahead prices. No key. Probed live 2026-12-03:
//
//   - GET /api/stroom/kwartierprijzen?uren=N (N 1..36) returns every
//     quarter-hour from the CURRENT one onward: from/till (ISO 8601 with
//     offset), price (all-in consumer EUR/kWh: market + energy tax + VAT
//   - average supplier markup), market_price (raw day-ahead, excl
//     taxes), price_excl_markup, supplier_markup. Prices can be null on
//     a source outage. resolution is PT15M, or PT60M on the hourly
//     fallback during ENTSO-E trouble (we expand those to 4 quarters so
//     the statistics stay uniform).
//   - /api/stroom/actueel (just the current quarter) is redundant: the
//     first kwartierprijzen entry is the same thing. We only use the
//     list.
//   - There is NO history endpoint. Everything the statistics need
//     (30-day mean/sd, minima, maxima) the bot has to collect itself, so
//     every fetched quarter is stored and kept for retainDays.
//   - Tomorrow is published once per day (day-ahead auction, around
//     13:00); until then the list ends at midnight (available_until).
//   - ETag works: If-None-Match returns 304 with no body. Cache-Control
//     max-age is at most 300s.
//   - Limits: 60/min, 1000/hour per IP. We poll once per quarter (96 a
//     day) plus !stroom on a cold cache.
//   - DOC MISMATCH: an invalid uren returns a 302 to the HTML homepage,
//     not the documented 422. We send Accept: application/json, refuse
//     redirects, and treat anything that is not a 200 with a JSON body
//     as a failed poll (keep the last known data, try next quarter).
//   - Attribution: the site asks for a link back when used on a
//     website. Not a website, but the usage text names the source.
//
// # Storage (ns stroom)
//
//   - "day YYYY-MM-DD" -> []quarter for that local (Europe/Amsterdam)
//     day. Per-day rows so a poll only rewrites the one or two days it
//     touched, through the Saver (off the dispatcher). Rows older than
//     retainDays are deleted once a day.
//   - "alerts" -> []*block, the alert state machine below, so a restart
//     neither re-announces nor forgets a pending warning.
//
// # Display
//
// !stroom: a summary line (current quarter, today's and tomorrow's
// range), a 2-row sparkline from today 00:00 to the end of the known
// data (unknown stretches, e.g. before the bot's first poll since the
// API has no history, as a dark grey "?"), at the finest resolution
// that fits conf stroom_graph_width (see graph), an axis with a ^ under
// now, and the 30-day statistics. The graph is the main
// event (Bram: "the graph is the most important part"). Prices are the
// all-in price, the market price is shown next to the current one.
//
// # Alerts
//
// Only to conf stroom_alert_channels (default #stroom; the bot has to be
// in it, the core drops messages to channels it is not in). Two kinds:
//
//   - "duur": a block where the all-in price sits at stroom_alert_sigma
//     (default 3) standard deviations above the 30-day mean. Prices are
//     fat-tailed, not normal, so 2.5 sigma would fire on ordinary winter
//     evening peaks; 3 is the starting point, tune it via telnet conf
//     with the botje_stroom_zscore metric as evidence. A block STARTS at
//     sigma and EXTENDS while the price stays above sigma-1: that
//     hysteresis is what makes the "weer gezakt" message mean "came down
//     significantly" instead of flapping around the threshold. No duur
//     alerts until warmupQuarters (7 days) of history are stored: a
//     baseline of two days is meaningless.
//   - "negatief": all-in price below zero. Fixed threshold, no
//     statistics, so it works from the first poll (Bram: "below 0 is
//     interesting", sigma-based lows are noise). Rare in practice
//     because energy tax is added on top of the market price.
//
// Blocks merge across gaps of up to mergeGap, so a single dip under the
// threshold does not produce two alerts. Each block goes through three
// messages, each sent at most once:
//
//  1. announce, as soon as a poll reveals it (usually around 13:00 for
//     tomorrow, when the day-ahead prices appear);
//  2. warn, stroom_warn_minutes (60) before it starts, skipped when the
//     announce came at most a poll interval (15min) more than that
//     ahead: "om 13:00 dure stroom" at 11:45 needs no echo at 12:00;
//  3. end, when the block is over and the next quarter is known.
//
// A message counts as sent only when it can actually be delivered: the
// core silently drops everything before the IRC welcome and to channels
// the bot is not in, and the first poll lands within a second of Load,
// long before the bot has joined #stroom after a restart. So blocks are
// stored with Announced == 0 and deliver() sends what is due once
// ctx.InChannel says an alert channel is reachable (review finding
// 2026-12-03: alerts found at startup were marked sent and lost). What
// is still undelivered after its moment passes is dropped silently
// instead of posted late: no warning after the block started, no end
// message more than endGrace after the end (a bot back up at 20:00
// must not say "kost weer geld: nu" with the 14:00 price). That also
// covers data that just stops (tomorrow never published): no follow-up
// quarter, so no end claim, closed after endGrace.
//
// Later polls update a known block (tomorrow's data can extend one
// across midnight) without re-announcing it. The state is checked by a
// tick at every whole minute (aligned, so "over 60 minuten" says 60),
// which also pushes the prometheus gauges.
//
// # Tomorrow digest
//
// When tomorrow's prices land (around 13:00) and tomorrow is "weird",
// tomorrow's 24h graph is posted to the alert channels, once per day
// (key digest, survives restarts, delivery-aware like the alerts).
// Weird = some HOURLY average of tomorrow sits at stroom_digest_sigma
// (default 2, 0 = off) above or below the 30-day mean (Bram: "only when
// there is weird data, relatively expensive or cheap"). Hourly, not
// quarterly: one odd quarter is not a weird day, and hourly is what the
// graph shows. 2 sigma on the low side is rarely reachable (the right
// tail inflates sigma and taxes keep the all-in price up), so cheap
// digests mean genuinely cheap days. Needs the warmup like duur alerts.
//
// # Bar colors
//
// Graph bars are colored by price LEVEL, the same bands as the current
// price (green cheap at -1 sigma, yellow +1, red at alert sigma, cyan
// negative), not by direction like the ticker graphs: for electricity
// "when is it cheap" is the question, rise/fall green/red put green on
// the expensive climb. During the warmup the bands come from the graph
// window itself, so the colors still mean cheap/expensive for that day.
package stroom

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"go-botje/internal/fetch"
	"go-botje/internal/format"
	"go-botje/internal/irc/cmd"
	"go-botje/internal/module"
)

const (
	apiURL = "https://www.dynamisch-tarief.nl/api/stroom/kwartierprijzen?uren=36"

	quarterSec = 15 * 60
	// baselineDays is the statistics window.
	baselineDays = 30
	// retainDays bounds storage: ~8640 quarters, small.
	retainDays = 90
	// warmupQuarters: 7 days of history before sigma alerts fire.
	warmupQuarters = 7 * 96
	// mergeGap joins blocks separated by at most this much.
	mergeGap = 30 * 60
	// endGrace: an end message later than this after the block's end
	// is dropped (bot was down, data stopped): late news is wrong news.
	endGrace = 15 * time.Minute
	// pollOffset lands polls just after a quarter boundary, when the
	// API's cache has rolled over.
	pollOffset = 30 * time.Second
	graphRows  = 2
)

// quarter is one 15-minute price, all prices EUR/kWh.
type quarter struct {
	From   int64   `json:"f"` // unix seconds
	Price  float64 `json:"p"` // all-in
	Market float64 `json:"m"`
}

// block is one alert, see the package doc.
type block struct {
	Kind      string  `json:"kind"` // kindHigh or kindNeg
	Start     int64   `json:"start"`
	End       int64   `json:"end"` // exclusive: till of the last quarter
	Peak      float64 `json:"peak"`
	PeakAt    int64   `json:"peak_at"`
	Z         float64 `json:"z"` // peak sigma at detection, duur only
	Warned    bool    `json:"warned"`
	Ended     bool    `json:"ended"`
	Announced int64   `json:"announced"` // unix; 0 = not delivered yet
}

const (
	kindHigh = "duur"
	kindNeg  = "negatief"
)

// stats is the 30-day baseline over past quarters.
type stats struct {
	N        int
	Mean, SD float64
	Min, Max quarter
}

func (s stats) ready() bool { return s.N >= warmupQuarters && s.SD > 0 }

func (s stats) z(p float64) float64 {
	if s.SD == 0 {
		return 0
	}
	return (p - s.Mean) / s.SD
}

// Module implements module.Module.
type Module struct {
	Now func() time.Time // injectable for tests
	Loc *time.Location   // display timezone, default Europe/Amsterdam

	ctx      *module.Context
	fetch    func(url string, opts fetch.Options, cb func(fetch.Result)) bool
	prices   map[int64]quarter
	blocks   []*block
	etag     string
	polling  bool
	waiters  []func(ok bool)
	pruned   string // local date of the last prune
	digest   string // local date of tomorrow last digest-checked
	pollGen  int
	unloaded bool
}

// New returns an unloaded stroom module.
func New() *Module { return &Module{} }

func (m *Module) Name() string { return "stroom" }

func (m *Module) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

func (m *Module) loc() *time.Location {
	if m.Loc == nil {
		if l, err := time.LoadLocation("Europe/Amsterdam"); err == nil {
			m.Loc = l
		} else {
			// the Dockerfile ships tzdata; without it every clock and
			// day boundary would silently be UTC
			slog.Warn("stroom: no Europe/Amsterdam tzdata, using local time", "err", err)
			m.Loc = time.Local
		}
	}
	return m.Loc
}

func (m *Module) Load(ctx *module.Context) error {
	m.ctx = ctx
	if m.fetch == nil {
		m.fetch = ctx.Fetch.Fetch
	}
	ctx.Conf.CreateString("stroom_alert_channels", "#stroom")
	ctx.Conf.CreateFloat("stroom_alert_sigma", 3)
	ctx.Conf.CreateInt("stroom_warn_minutes", 60)
	ctx.Conf.CreateFloat("stroom_digest_sigma", 2)
	ctx.Conf.CreateInt("stroom_graph_width", 80)

	m.prices = make(map[int64]quarter)
	rows, err := ctx.Store.GetAll(m.Name())
	if err != nil {
		return fmt.Errorf("stroom: load: %w", err)
	}
	for name, raw := range rows {
		switch {
		case strings.HasPrefix(name, "day "):
			var qs []quarter
			if json.Unmarshal(raw, &qs) == nil {
				for _, q := range qs {
					m.prices[q.From] = q
				}
			}
		case name == "alerts":
			_ = json.Unmarshal(raw, &m.blocks)
		case name == "digest":
			_ = json.Unmarshal(raw, &m.digest)
		}
	}
	ctx.Cmd.Register(m.Name(), "stroom", m.cbStroom)
	m.prune()
	m.poll(nil)
	m.schedulePoll()
	m.scheduleTick()
	return nil
}

func (m *Module) Unload() error {
	m.unloaded = true
	m.ctx.Cmd.UnregisterModule(m.Name())
	return nil
}

// --- fetching ---

// apiResponse is the kwartierprijzen body; prices are pointers because
// the API sends null on a source outage.
type apiResponse struct {
	Resolution string `json:"resolution"`
	Prices     []struct {
		From   string   `json:"from"`
		Till   string   `json:"till"`
		Price  *float64 `json:"price"`
		Market *float64 `json:"market_price"`
	} `json:"prices"`
}

// parseResponse turns an API body into quarters. Hourly entries (the
// PT60M fallback) are expanded to four quarters; null prices skipped.
func parseResponse(body []byte) ([]quarter, error) {
	var r apiResponse
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("stroom: not json: %w", err)
	}
	var out []quarter
	for _, p := range r.Prices {
		if p.Price == nil {
			continue
		}
		from, err1 := time.Parse(time.RFC3339, p.From)
		till, err2 := time.Parse(time.RFC3339, p.Till)
		if err1 != nil || err2 != nil || !till.After(from) {
			continue
		}
		market := 0.0
		if p.Market != nil {
			market = *p.Market
		}
		for t := from.Unix(); t < till.Unix(); t += quarterSec {
			out = append(out, quarter{From: t, Price: *p.Price, Market: market})
		}
	}
	return out, nil
}

// poll fetches the price list. done (may be nil) runs once the poll
// lands, ok reporting whether we now have a current price. Concurrent
// callers queue behind the poll in flight.
func (m *Module) poll(done func(ok bool)) {
	if done != nil {
		m.waiters = append(m.waiters, done)
	}
	if m.polling {
		return
	}
	m.polling = true
	opts := fetch.Options{
		Headers:    map[string]string{"Accept": "application/json"},
		NoRedirect: true, // a 302 means "bad request" here, see doc
		Timeout:    20 * time.Second,
	}
	if m.etag != "" {
		opts.Headers["If-None-Match"] = m.etag
	}
	started := m.fetch(apiURL, opts, func(res fetch.Result) {
		m.polling = false
		if m.unloaded {
			return
		}
		switch {
		case res.Err != nil:
			// keep the last known data; next quarter tries again
		case res.Status == 304:
			// nothing new
		case res.Status == 200:
			qs, err := parseResponse(res.Body)
			if err == nil && len(qs) > 0 {
				m.ingest(qs)
				m.etag = res.Headers.Get("ETag")
			}
		}
		m.checkDigest() // before detect: the graph, then its alerts
		m.detect()
		_, ok := m.current()
		w := m.waiters
		m.waiters = nil
		for _, fn := range w {
			fn(ok)
		}
	})
	if !started {
		// single-flight refused (same url already in flight): do not
		// stay "polling" forever, that froze every later poll and left
		// !stroom waiters unanswered
		m.polling = false
		w := m.waiters
		m.waiters = nil
		for _, fn := range w {
			fn(false)
		}
	}
}

// schedulePoll re-polls just after the next quarter boundary.
func (m *Module) schedulePoll() {
	now := m.now()
	next := now.Truncate(quarterSec * time.Second).Add(quarterSec*time.Second + pollOffset)
	m.pollGen++
	gen := m.pollGen
	m.ctx.Sched.After(next.Sub(now), func() {
		if m.unloaded || gen != m.pollGen {
			return
		}
		m.poll(nil)
		m.schedulePoll()
	})
}

// ingest stores quarters and marks their day rows dirty.
func (m *Module) ingest(qs []quarter) {
	days := map[string]bool{}
	for _, q := range qs {
		m.prices[q.From] = q
		days[m.dayKey(q.From)] = true
	}
	for day := range days {
		m.ctx.Saver.Mark(m.Name(), "day "+day, func() any { return m.dayQuarters(day) })
	}
}

func (m *Module) dayKey(unix int64) string {
	return time.Unix(unix, 0).In(m.loc()).Format("2006-01-02")
}

func (m *Module) dayQuarters(day string) []quarter {
	var out []quarter
	for _, q := range m.prices {
		if m.dayKey(q.From) == day {
			out = append(out, q)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].From < out[j].From })
	return out
}

// prune drops quarters and day rows past retainDays, once per day.
func (m *Module) prune() {
	today := m.now().In(m.loc()).Format("2006-01-02")
	if m.pruned == today {
		return
	}
	m.pruned = today
	cutoff := m.now().AddDate(0, 0, -retainDays).Unix()
	for t := range m.prices {
		if t < cutoff {
			delete(m.prices, t)
		}
	}
	cutDay := m.dayKey(cutoff)
	if names, err := m.ctx.Store.Names(m.Name()); err == nil {
		for _, n := range names {
			if day, ok := strings.CutPrefix(n, "day "); ok && day < cutDay {
				_ = m.ctx.Store.Delete(m.Name(), n)
			}
		}
	}
}

// --- queries over the stored prices ---

// between returns the stored quarters with from <= From < to, sorted.
func (m *Module) between(from, to int64) []quarter {
	var out []quarter
	for t, q := range m.prices {
		if t >= from && t < to {
			out = append(out, q)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].From < out[j].From })
	return out
}

// current is the quarter covering now.
func (m *Module) current() (quarter, bool) {
	now := m.now().Unix()
	q, ok := m.prices[now-now%quarterSec]
	return q, ok
}

// baseline computes the 30-day statistics over past quarters (the
// current one included: it is real, not a forecast).
func (m *Module) baseline() stats {
	now := m.now().Unix()
	qs := m.between(now-baselineDays*86400, now+1)
	var s stats
	if len(qs) == 0 {
		return s
	}
	s.N = len(qs)
	s.Min, s.Max = qs[0], qs[0]
	sum := 0.0
	for _, q := range qs {
		sum += q.Price
		if q.Price < s.Min.Price {
			s.Min = q
		}
		if q.Price > s.Max.Price {
			s.Max = q
		}
	}
	s.Mean = sum / float64(s.N)
	v := 0.0
	for _, q := range qs {
		v += (q.Price - s.Mean) * (q.Price - s.Mean)
	}
	if s.N > 1 {
		s.SD = math.Sqrt(v / float64(s.N-1))
	}
	return s
}

// findBlocks finds runs of contiguous quarters that contain at least
// one seed and are extended while keep holds, merged over small gaps.
// high picks the peak as maximum, otherwise minimum.
func findBlocks(qs []quarter, seed, keep func(quarter) bool, kind string, high bool) []*block {
	var out []*block
	covered := -1
	for i, q := range qs {
		if i <= covered || !seed(q) {
			continue
		}
		lo, hi := i, i
		for lo > 0 && qs[lo-1].From == qs[lo].From-quarterSec && keep(qs[lo-1]) && lo-1 > covered {
			lo--
		}
		for hi+1 < len(qs) && qs[hi+1].From == qs[hi].From+quarterSec && keep(qs[hi+1]) {
			hi++
		}
		covered = hi
		b := &block{Kind: kind, Start: qs[lo].From, End: qs[hi].From + quarterSec,
			Peak: qs[lo].Price, PeakAt: qs[lo].From}
		for _, p := range qs[lo : hi+1] {
			if (high && p.Price > b.Peak) || (!high && p.Price < b.Peak) {
				b.Peak, b.PeakAt = p.Price, p.From
			}
		}
		if n := len(out); n > 0 && b.Start-out[n-1].End <= mergeGap {
			prev := out[n-1]
			prev.End = b.End
			if (high && b.Peak > prev.Peak) || (!high && b.Peak < prev.Peak) {
				prev.Peak, prev.PeakAt = b.Peak, b.PeakAt
			}
			continue
		}
		out = append(out, b)
	}
	return out
}

// --- alerts ---

// detect scans the current and future quarters for alert blocks,
// announcing new ones and updating known ones.
func (m *Module) detect() {
	now := m.now().Unix()
	upcoming := m.between(now-now%quarterSec, math.MaxInt64)
	var found []*block
	found = append(found, findBlocks(upcoming,
		func(q quarter) bool { return q.Price < 0 },
		func(q quarter) bool { return q.Price < 0 },
		kindNeg, false)...)
	base := m.baseline()
	if base.ready() {
		sigma := m.ctx.Conf.Float("stroom_alert_sigma")
		found = append(found, findBlocks(upcoming,
			func(q quarter) bool { return base.z(q.Price) >= sigma },
			func(q quarter) bool { return base.z(q.Price) >= sigma-1 },
			kindHigh, true)...)
		for _, b := range found {
			if b.Kind == kindHigh {
				b.Z = base.z(b.Peak)
			}
		}
	}
	changed := false
	for _, f := range found {
		if old := m.known(f); old != nil {
			// tomorrow's data can extend a block past midnight; keep
			// the original start (it may be in the past now). f only
			// sees the quarters from now on, so its peak is compared,
			// not copied: a past peak is still the peak.
			if f.End != old.End {
				old.End, changed = f.End, true
			}
			if (f.Kind == kindHigh && f.Peak > old.Peak) || (f.Kind == kindNeg && f.Peak < old.Peak) {
				old.Peak, old.PeakAt, old.Z = f.Peak, f.PeakAt, f.Z
				changed = true
			}
			continue
		}
		m.blocks = append(m.blocks, f) // Announced 0: deliver() posts it
		changed = true
	}
	if changed {
		m.markBlocks()
	}
	m.deliver()
}

// known finds a live stored block of the same kind overlapping (or
// within mergeGap of) b. Ended blocks never match: a fresh block right
// after one that already said "weer gezakt" is news, not an update.
func (m *Module) known(b *block) *block {
	for _, o := range m.blocks {
		if !o.Ended && o.Kind == b.Kind && b.Start <= o.End+mergeGap && o.Start <= b.End+mergeGap {
			return o
		}
	}
	return nil
}

func (m *Module) warnLead() time.Duration {
	return time.Duration(m.ctx.Conf.Int("stroom_warn_minutes")) * time.Minute
}

func (m *Module) markBlocks() {
	m.ctx.Saver.Mark(m.Name(), "alerts", func() any { return m.blocks })
}

// reachable lists the alert channels a message would actually arrive
// in right now (see the package doc on delivery).
func (m *Module) reachable() []string {
	var out []string
	for _, ch := range splitList(m.ctx.Conf.String("stroom_alert_channels")) {
		if m.ctx.InChannel == nil || m.ctx.InChannel(ch) {
			out = append(out, ch)
		}
	}
	return out
}

// deliver walks the alert state machine: announce, warn, end, each sent
// once and only when reachable, dropped silently when its moment passed.
func (m *Module) deliver() {
	now := m.now()
	nowU := now.Unix()
	chans := m.reachable()
	send := func(msg string) {
		for _, ch := range chans {
			m.ctx.Privmsg(ch, msg)
		}
	}
	can := len(chans) > 0
	changed := false
	var base *stats
	for _, b := range m.blocks {
		if b.Ended {
			continue
		}
		start := time.Unix(b.Start, 0)
		if b.Announced == 0 {
			if nowU >= b.End {
				b.Announced, b.Warned, b.Ended, changed = nowU, true, true, true
				continue // over before anyone could hear about it
			}
			if !can {
				continue
			}
			if base == nil {
				st := m.baseline()
				base = &st
			}
			b.Announced, changed = nowU, true
			if start.Sub(now) <= m.warnLead()+quarterSec*time.Second {
				b.Warned = true // close enough: the announce is the warning
			}
			send(m.announceText(b, *base))
		}
		if !b.Warned {
			switch {
			case !now.Before(start):
				b.Warned, changed = true, true // too late to warn
			case can && !now.Before(start.Add(-m.warnLead())):
				b.Warned, changed = true, true
				send(m.warnText(b))
			}
		}
		if nowU >= b.End {
			next, known := m.prices[b.End]
			switch {
			case now.Sub(time.Unix(b.End, 0)) > endGrace:
				b.Ended, changed = true, true // late news is wrong news
			case known && can:
				b.Ended, changed = true, true
				send(m.endText(b, next))
			}
		}
	}
	if changed {
		m.markBlocks()
	}
}

// scheduleTick runs tick at every whole minute.
func (m *Module) scheduleTick() {
	now := m.now()
	m.ctx.Sched.After(now.Truncate(time.Minute).Add(time.Minute).Sub(now), func() {
		if m.unloaded {
			return
		}
		m.tick()
		m.scheduleTick()
	})
}

// tick delivers due alerts, forgets old ones, prunes, pushes metrics.
func (m *Module) tick() {
	nowU := m.now().Unix()
	keep := m.blocks[:0]
	for _, b := range m.blocks {
		if b.Ended && nowU-b.End > 2*86400 {
			continue
		}
		keep = append(keep, b)
	}
	if len(keep) != len(m.blocks) {
		m.markBlocks()
	}
	m.blocks = keep
	m.checkDigest()
	m.deliver()
	m.prune()
	m.pushMetrics()
}

func (m *Module) pushMetrics() {
	reg := m.ctx.Metrics
	if reg == nil {
		return
	}
	base := m.baseline()
	reg.SetGauge("botje_stroom_baseline_samples", nil, float64(base.N))
	reg.SetGauge("botje_stroom_baseline_mean_eur", nil, base.Mean)
	reg.SetGauge("botje_stroom_baseline_sd_eur", nil, base.SD)
	if q, ok := m.current(); ok {
		reg.SetGauge("botje_stroom_price_eur", map[string]string{"price": "allin"}, q.Price)
		reg.SetGauge("botje_stroom_price_eur", map[string]string{"price": "market"}, q.Market)
		if base.SD > 0 {
			reg.SetGauge("botje_stroom_zscore", nil, base.z(q.Price))
		}
	}
}

// --- texts ---

func (m *Module) clock(unix int64) string {
	return time.Unix(unix, 0).In(m.loc()).Format("15:04")
}

// dayLabel names the day of t relative to now: vandaag/morgen, or a
// date for anything else (only reachable via stored history).
func (m *Module) dayLabel(unix int64) string {
	t := time.Unix(unix, 0).In(m.loc())
	ny, nm, nd := m.now().In(m.loc()).Date()
	today := time.Date(ny, nm, nd, 0, 0, 0, 0, m.loc())
	switch {
	case !t.Before(today) && t.Before(today.AddDate(0, 0, 1)):
		return "vandaag"
	case !t.Before(today.AddDate(0, 0, 1)) && t.Before(today.AddDate(0, 0, 2)):
		return "morgen"
	}
	return m.date(unix)
}

var monthsNL = []string{"jan", "feb", "mrt", "apr", "mei", "jun", "jul", "aug", "sep", "okt", "nov", "dec"}

func (m *Module) date(unix int64) string {
	t := time.Unix(unix, 0).In(m.loc())
	return fmt.Sprintf("%d %s", t.Day(), monthsNL[t.Month()-1])
}

// span renders a block's time range: "morgen 17:00-19:30", or "nu tot
// 19:30" once it has started.
func (m *Module) span(b *block) string {
	if m.now().Unix() >= b.Start {
		return "nu tot " + m.clock(b.End)
	}
	return fmt.Sprintf("%s %s-%s", m.dayLabel(b.Start), m.clock(b.Start), m.clock(b.End))
}

// euro renders a price Dutch style in cents precision: €1,09 / -€0,03.
func euro(v float64) string {
	v = math.Round(v*100) / 100 // no "-€0,00" for -0.004
	if v == 0 {
		v = 0 // rounding -0.004 gives negative zero, which fmt signs
	}
	sign := ""
	if v < 0 {
		sign, v = "-", -v
	}
	return sign + "€" + strings.Replace(fmt.Sprintf("%.2f", v), ".", ",", 1)
}

func sigmaStr(z float64) string {
	return strings.Replace(fmt.Sprintf("%+.1fσ", z), ".", ",", 1)
}

func (m *Module) announceText(b *block, base stats) string {
	if b.Kind == kindNeg {
		return fmt.Sprintf("⚡ {C}Negatieve stroomprijs{/} %s: laagste {C}%s{/}/kWh om %s. Gratis stroom, aan de wasmachine!",
			m.span(b), euro(b.Peak), m.clock(b.PeakAt))
	}
	record := ""
	if b.Peak > base.Max.Price {
		record = ", duurder dan alles van de afgelopen 30 dagen"
	}
	return fmt.Sprintf("⚡ {R}Dure stroom{/} %s: piek {R}%s{/}/kWh om %s (%s, 30d gem %s ±%s%s)",
		m.span(b), euro(b.Peak), m.clock(b.PeakAt), sigmaStr(b.Z), euro(base.Mean), strings.TrimPrefix(euro(base.SD), "€"), record)
}

func (m *Module) warnText(b *block) string {
	mins := int(math.Round(time.Unix(b.Start, 0).Sub(m.now()).Minutes()))
	if b.Kind == kindNeg {
		return fmt.Sprintf("⚡ Over %d minuten {C}negatieve stroomprijs{/}: %s-%s, laagste {C}%s{/}/kWh om %s",
			mins, m.clock(b.Start), m.clock(b.End), euro(b.Peak), m.clock(b.PeakAt))
	}
	return fmt.Sprintf("⚡ Over %d minuten {R}dure stroom{/}: %s-%s, piek {R}%s{/}/kWh om %s",
		mins, m.clock(b.Start), m.clock(b.End), euro(b.Peak), m.clock(b.PeakAt))
}

func (m *Module) endText(b *block, next quarter) string {
	if b.Kind == kindNeg {
		return fmt.Sprintf("Stroom kost weer geld: nu %s/kWh.", euro(next.Price))
	}
	return fmt.Sprintf("{g}Stroomprijs weer gezakt{/}: nu %s/kWh (piek was %s om %s).",
		euro(next.Price), euro(b.Peak), m.clock(b.PeakAt))
}

// --- !stroom ---

const usage = "Gebruik: !stroom [breedte] = stroomprijs nu en vandaag/morgen als grafiek, all-in per kWh (beurs + energiebelasting + btw + gemiddelde opslag). Breder scherm? !stroom 120 geeft een fijnere grafiek. Bron: dynamisch-tarief.nl (ENTSO-E)."

func (m *Module) cbStroom(d *cmd.Data) bool {
	channel := d.Event.Channel
	arg := strings.ToLower(strings.TrimSpace(d.Data))
	switch arg {
	case "?", "help", "hulp":
		m.ctx.Privmsg(channel, usage)
		return true
	}
	// "!stroom 120": graph width for this reply only (Bram: "add an
	// option to make it wider"). Clamped: below minWidth nothing
	// readable fits, and graph() also keeps every row under the IRC
	// line limit whatever is asked. Anything else is ignored.
	width := m.ctx.Conf.Int("stroom_graph_width")
	if n, err := strconv.Atoi(arg); err == nil {
		width = min(max(n, minWidth), maxWidth)
	}
	if _, ok := m.current(); ok {
		m.reply(channel, width)
		return true
	}
	m.poll(func(ok bool) {
		if !ok {
			m.ctx.Privmsg(channel, "Geen stroomprijzen beschikbaar, dynamisch-tarief.nl geeft niks terug. Later nog eens.")
			return
		}
		m.reply(channel, width)
	})
	return true
}

func (m *Module) reply(channel string, width int) {
	for _, line := range m.render(width) {
		m.ctx.Privmsg(channel, line)
	}
}

// priceColor tags the current price: red at alert level, yellow above
// one sigma, green below minus one, cyan when negative.
func priceColor(p float64, base stats, sigma float64) string {
	if !base.ready() {
		return levelColor(p, 0, 0, sigma)
	}
	return levelColor(p, base.Mean, base.SD, sigma)
}

// levelColor is priceColor against any mean/sd; sd 0 = only the
// negative band applies.
func levelColor(p, mean, sd, sigma float64) string {
	if p < 0 {
		return "{C}"
	}
	if sd <= 0 {
		return "{/}"
	}
	switch z := (p - mean) / sd; {
	case z >= sigma:
		return "{R}"
	case z >= 1:
		return "{y}"
	case z <= -1:
		return "{g}"
	}
	return "{/}"
}

// rangeOf is the min and max quarter of a day's known prices.
func rangeOf(qs []quarter) (lo, hi quarter) {
	lo, hi = qs[0], qs[0]
	for _, q := range qs {
		if q.Price < lo.Price {
			lo = q
		}
		if q.Price > hi.Price {
			hi = q
		}
	}
	return lo, hi
}

// render builds the !stroom reply. Caller guarantees a current quarter.
func (m *Module) render(width int) []string {
	cur, _ := m.current()
	base := m.baseline()
	sigma := m.ctx.Conf.Float("stroom_alert_sigma")
	now := m.now().In(m.loc())
	y, mo, d := now.Date()
	today := time.Date(y, mo, d, 0, 0, 0, 0, m.loc())
	tomorrow := today.AddDate(0, 0, 1)

	line := fmt.Sprintf("{B}{b}Stroom{/} nu (%s-%s): %s%s{/}/kWh (beurs %s)",
		m.clock(cur.From), m.clock(cur.From+quarterSec), priceColor(cur.Price, base, sigma), euro(cur.Price), euro(cur.Market))
	if base.ready() {
		line += " " + sigmaStr(base.z(cur.Price))
	}
	if qs := m.between(today.Unix(), tomorrow.Unix()); len(qs) > 0 {
		lo, hi := rangeOf(qs)
		line += fmt.Sprintf(" | vandaag %s (%s) tot %s (%s)", euro(lo.Price), m.clock(lo.From), euro(hi.Price), m.clock(hi.From))
	}
	if qs := m.between(tomorrow.Unix(), tomorrow.AddDate(0, 0, 1).Unix()); len(qs) > 0 {
		lo, hi := rangeOf(qs)
		line += fmt.Sprintf(" | morgen %s (%s) tot %s (%s)", euro(lo.Price), m.clock(lo.From), euro(hi.Price), m.clock(hi.From))
	} else {
		line += " | morgen nog niet bekend (rond 13:00)"
	}
	out := []string{line}
	out = append(out, m.graph(today.Unix(), math.MaxInt64, base, sigma, width)...)

	if base.ready() {
		out = append(out, fmt.Sprintf("30 dagen: gem %s ±%s, laagst %s (%s %s), hoogst %s (%s %s)",
			euro(base.Mean), strings.TrimPrefix(euro(base.SD), "€"),
			euro(base.Min.Price), m.date(base.Min.From), m.clock(base.Min.From),
			euro(base.Max.Price), m.date(base.Max.From), m.clock(base.Max.From)))
	} else {
		// at least 1: enough samples with zero spread (a flat week of
		// fixed prices) is not ready either and printed "Nog -1"
		days := max(1, int(math.Ceil(float64(warmupQuarters-base.N)/96)))
		out = append(out, fmt.Sprintf("Nog %d dag(en) meten voor gemiddelde, σ en prijsalarmen.", days))
	}
	return out
}

// buckets averages the stored prices per step seconds from from (a
// local midnight) up to to or the last known quarter, whichever is
// first. A bucket without data is NaN: unknown, drawn as a grey "?"
// (Bram: before the bot's first poll, and source outages mid-list, are
// unknown, not cheap and not "same as before"). All-unknown = nil.
func (m *Module) buckets(from, to, step int64) (values []float64, starts []int64) {
	last := int64(math.MinInt64)
	for t := range m.prices {
		last = max(last, t)
	}
	known := false
	for b := from; b < to && b <= last; b += step {
		qs := m.between(b, b+step)
		v := math.NaN()
		if len(qs) > 0 {
			sum := 0.0
			for _, q := range qs {
				sum += q.Price
			}
			v, known = sum/float64(len(qs)), true
		}
		values = append(values, v)
		starts = append(starts, b)
	}
	if !known {
		return nil, nil
	}
	return values, starts
}

// hourly is buckets per hour without the unknown hours: what the
// digest judges.
func (m *Module) hourly(from, to int64) (values []float64, hours []int64) {
	vs, hs := m.buckets(from, to, 3600)
	for i, v := range vs {
		if !math.IsNaN(v) {
			values = append(values, v)
			hours = append(hours, hs[i])
		}
	}
	return values, hours
}

// steps are the graph resolutions, finest first (whole quarters, so
// every bucket boundary is a price boundary and 6-hourly labels still
// land on a bucket start), with the axis wording.
var steps = []struct {
	sec  int64
	name string
}{
	{quarterSec, "per kwartier"},
	{2 * quarterSec, "per half uur"},
	{3 * quarterSec, "per 3 kwartier"},
	{4 * quarterSec, "per uur"},
}

// maxRowBytes bounds one graph row on the wire: the core splits a
// line at 448 bytes INCLUDING "PRIVMSG #channel :", and a split graph
// row is garbage. Each bar is 3 bytes of UTF-8 plus color codes, so a
// wide graph hits this long before the column width does.
const maxRowBytes = 400

// graph widths a user may ask for with "!stroom <breedte>".
const minWidth, maxWidth = 30, 400

// graph renders [from, to) as graphRows rows of sparkline colored by
// price level with the range on the right, then an axis with a label
// every 6 hours and a ^ under the bar holding now. The resolution is
// the finest step whose rows (bars + price label) fit width columns
// AND maxRowBytes on the wire; when none fits, hours. width is conf
// stroom_graph_width (default 80: Bram, "fits on my screen, but maybe
// don't if it exceeds 80 chars"; a wrapped graph row is unreadable) or
// the "!stroom <breedte>" argument. At 80: quarters up to 18h, half
// hours for a full day, 45 minutes for today+tomorrow; ~105 gets
// quarters for a full day.
func (m *Module) graph(from, to int64, base stats, sigma float64, width int) []string {
	var values []float64
	var starts []int64
	var rows []string
	st := steps[len(steps)-1]
	for _, s := range steps {
		values, starts = m.buckets(from, to, s.sec)
		if values == nil {
			return nil
		}
		st = s
		rows = m.sparkRows(values, base, sigma)
		if utf8.RuneCountInString(format.Strip(rows[0])) <= width && rowsFitWire(rows) {
			break
		}
	}

	// labels on whole hours divisible by 6; the graph starts at a
	// midnight, so the first bar is always labeled "00"
	axis := []rune(strings.Repeat(" ", len(values)+2))
	for i, b := range starts {
		t := time.Unix(b, 0).In(m.loc())
		if t.Minute() == 0 && t.Hour()%6 == 0 {
			copy(axis[i:], []rune(fmt.Sprintf("%02d", t.Hour())))
		}
	}
	// now marker, only where it does not overwrite a label
	now := m.now().Unix()
	for i, b := range starts {
		if now >= b && now < b+st.sec {
			if axis[i] == ' ' {
				axis[i] = '^'
			}
			break
		}
	}
	line := strings.TrimRight(string(axis), " ")
	out := "{c}" + line + "{/}"
	if utf8.RuneCountInString(line)+1+utf8.RuneCountInString(st.name) <= width {
		out += " " + st.name
	}
	return append(rows, out)
}

// sparkRows renders the colored graph rows with the range labels.
func (m *Module) sparkRows(values []float64, base stats, sigma float64) []string {
	lo, hi := math.Inf(1), math.Inf(-1)
	for _, v := range values {
		if !math.IsNaN(v) {
			lo, hi = math.Min(lo, v), math.Max(hi, v)
		}
	}
	mean, sd := base.Mean, base.SD
	if !base.ready() {
		mean, sd = meanSD(values)
	}
	rows := format.SparklineColored(values, graphRows, func(i int) string {
		if math.IsNaN(values[i]) {
			return "{k}"
		}
		return levelColor(values[i], mean, sd, sigma)
	})
	// both labels padded to one width, so either row measures the line
	label := max(utf8.RuneCountInString(euro(hi)), utf8.RuneCountInString(euro(lo)))
	rows[0] += fmt.Sprintf("{/} %*s", label, euro(hi))
	rows[len(rows)-1] += fmt.Sprintf("{/} %*s", label, euro(lo))
	return rows
}

// rowsFitWire reports whether every row stays under maxRowBytes both
// tagged (what the core's line splitter measures) and as mIRC codes.
func rowsFitWire(rows []string) bool {
	for _, r := range rows {
		if len(r) > maxRowBytes || len(format.ToIRC(r)) > maxRowBytes {
			return false
		}
	}
	return true
}

// meanSD of the known (non-NaN) values.
func meanSD(all []float64) (mean, sd float64) {
	var vs []float64
	for _, v := range all {
		if !math.IsNaN(v) {
			vs = append(vs, v)
		}
	}
	if len(vs) < 2 {
		return 0, 0
	}
	for _, v := range vs {
		mean += v
	}
	mean /= float64(len(vs))
	for _, v := range vs {
		sd += (v - mean) * (v - mean)
	}
	return mean, math.Sqrt(sd / float64(len(vs)-1))
}

var weekdaysNL = []string{"zo", "ma", "di", "wo", "do", "vr", "za"}

// checkDigest posts tomorrow's graph once, when tomorrow is complete
// and weird (see the package doc). The day is only marked done once it
// was judged normal or the post was delivered.
func (m *Module) checkDigest() {
	th := m.ctx.Conf.Float("stroom_digest_sigma")
	if th <= 0 {
		return
	}
	now := m.now().In(m.loc())
	y, mo, d := now.Date()
	start := time.Date(y, mo, d+1, 0, 0, 0, 0, m.loc())
	end := time.Date(y, mo, d+2, 0, 0, 0, 0, m.loc())
	day := start.Format("2006-01-02")
	if m.digest == day {
		return
	}
	if _, complete := m.prices[end.Unix()-quarterSec]; !complete {
		return // not published yet (or only partly)
	}
	base := m.baseline()
	if !base.ready() {
		return
	}
	values, hours := m.hourly(start.Unix(), end.Unix())
	hiI, loI := 0, 0
	for i, v := range values {
		if v > values[hiI] {
			hiI = i
		}
		if v < values[loI] {
			loI = i
		}
	}
	high, low := base.z(values[hiI]) >= th, base.z(values[loI]) <= -th
	if !high && !low {
		m.markDigest(day) // normal day: checked, nothing to say
		return
	}
	chans := m.reachable()
	if len(chans) == 0 {
		return // retry next tick, tomorrow stays tomorrow until midnight
	}
	title := "{g}goedkope uren{/}"
	switch {
	case high && low:
		title = "{y}grote prijsverschillen{/}"
	case high:
		title = "{R}dure uren{/}"
	}
	dayMean, _ := meanSD(values)
	lines := []string{fmt.Sprintf("📊 Morgen (%s %s) %s: gem %s (30d %s), laagst %s om %s, hoogst %s om %s",
		weekdaysNL[start.Weekday()], m.date(start.Unix()), title, euro(dayMean), euro(base.Mean),
		euro(values[loI]), m.clock(hours[loI]), euro(values[hiI]), m.clock(hours[hiI]))}
	lines = append(lines, m.graph(start.Unix(), end.Unix(), base, m.ctx.Conf.Float("stroom_alert_sigma"),
		m.ctx.Conf.Int("stroom_graph_width"))...)
	for _, ch := range chans {
		for _, l := range lines {
			m.ctx.Privmsg(ch, l)
		}
	}
	m.markDigest(day)
}

func (m *Module) markDigest(day string) {
	m.digest = day
	m.ctx.Saver.Mark(m.Name(), "digest", func() any { return m.digest })
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' }) {
		out = append(out, p)
	}
	return out
}
