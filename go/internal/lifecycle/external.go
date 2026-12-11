package lifecycle

import (
	"context"
	"fmt"
	"math/rand/v2"
	"sort"
	"strings"
	"time"

	"awgrotator/internal/globalping"
	"awgrotator/internal/node"
	"awgrotator/internal/redatlas"
)

// The outside check asks probes in Russia whether they can reach the server.
//
// Which probes matters more than how many. Servers have died for the people
// using them while probes in Russian datacenters still reached them: blocking
// is done by the providers people use at home and on the phone, and datacenter
// networks are not behind the same filters. So the verdict rests on probes in
// home and mobile networks; the datacenter ones are asked too and written down,
// so that the record can show later which of the two told the truth.
//
// And which traffic matters: the tunnel is UDP. Each probe is asked twice, by
// ping and by a UDP question to a port next to the tunnel's that the server
// itself answers. A probe counts as reaching the server only if both got
// through.
//
// Globalping has few home probes in Russia (36 at the end of 2026, a quarter
// of them really hosters), so they are not left to chance: the home probes are
// asked for by network and city, one per place, from the list of probes online
// at the moment, the known hosters left out.
//
// Red Atlas adds its own points to the pool. Its live check opens a TCP or TLS
// connection rather than sending UDP, so its home points vouch for the address
// not being blocked, not for UDP getting through. It also tells what the block
// registry says of the address and whether connections to its /24 are cut
// after 16 KB; those are written down and change nothing.
//
// Abroad is asked only to tell a dead server from a blocked one, so two
// probes there are enough.

// UDPTarget is where the server answers the outside check over UDP: a port next
// to the tunnel's and a name only this server answers to, with the address the
// answer carries.
type UDPTarget struct {
	Port int
	Name string
	Want string
}

// ExternalDetail is what one outside check found.
type ExternalDetail struct {
	// Target and Control are what the verdict is made of: probes in home and
	// mobile networks in the target country, and probes abroad, each counted
	// as reaching the server only when every kind of traffic asked got
	// through.
	Target, Control Reach

	// Home, Datacenter and Abroad break it down per kind of traffic. Only ICMP
	// and UDP are used.
	Home, Datacenter, Abroad Tally

	// UDP says whether the UDP question was asked. It is not when the server
	// has no responder (an older node) or the question could not be sent.
	UDP bool

	// Datacenters says the verdict had to lean on datacenter probes because too
	// few home ones were available.
	Datacenters bool

	// Failed names the home networks that did not reach the server, as
	// "AS12389 Kostroma: udp".
	Failed []string

	// Note says why something expected is missing, such as the UDP question.
	Note string

	// Atlas is what Red Atlas said, nil when it was not asked.
	Atlas *AtlasDetail

	// home and dc count the Globalping probes that got every kind of traffic
	// through, for adding Red Atlas's points in.
	home, dc Reach
}

// AtlasDetail is Red Atlas's part of one outside check.
type AtlasDetail struct {
	// Home, DC and Control count its points that connected: home networks in
	// Russia, hosters in Russia, and abroad. Home and Control are in the
	// verdict.
	Home    [2]int `json:"home"`
	DC      [2]int `json:"dc"`
	Control [2]int `json:"ctl"`

	// Proto and Port are what its points tried, such as tcp 22.
	Proto string `json:"proto,omitempty"`
	Port  int    `json:"port,omitempty"`

	// Cached says Red Atlas answered with a check made less than 10 minutes
	// earlier.
	Cached bool `json:"cached,omitempty"`

	// Registry says what the block registry has on the address: "нет",
	// "заблокирован" or "в белом списке". Empty when the live check failed.
	Registry string `json:"reg,omitempty"`

	// Subnet is Red Atlas's own verdict on the /24 from its rounds, and Cut
	// what it saw of the 16 KB cut there.
	Subnet string `json:"subnet,omitempty"`
	Cut    string `json:"cut,omitempty"`
	CutRed bool   `json:"cut_red,omitempty"`

	// Err says why the live check gave nothing.
	Err string `json:"err,omitempty"`

	// failed names its home points that did not connect, for
	// ExternalDetail.Failed.
	failed []string
}

// AtlasAsker is what the outside check needs of Red Atlas.
type AtlasAsker interface {
	LiveCheck(ctx context.Context, ip string) (redatlas.Check, error)
	SubnetOf(ctx context.Context, ip string) (redatlas.Subnet, error)
}

// atlasTimeout bounds how long a round waits for Red Atlas: its live check
// takes 5 to 10 seconds, or longer when it queues.
const atlasTimeout = 60 * time.Second

// DetailedProber is a Prober that can also say how each kind of network and
// each kind of traffic came out.
type DetailedProber interface {
	Prober
	ReachDetail(ctx context.Context, ip string) (ExternalDetail, error)
}

// How many probes of each kind one check asks for. Every probe of every
// measurement counts against the free allowance of 250 an hour per address:
// two measurements of 16 probes every ten minutes use 192 of it.
const (
	homeProbes       = 12
	datacenterProbes = 2
	controlProbes    = 2

	// minHomeProbes is how many home probes the verdict needs. With fewer, the
	// datacenter ones are counted in with them.
	minHomeProbes = 3
)

// hostingASNs are networks whose probes Globalping tags as home connections
// although the networks belong to hosting companies. They are counted with the
// datacenters.
var hostingASNs = map[int]bool{
	9123:   true, // Timeweb
	16262:  true, // Datacheap
	48282:  true, // Hosting technology (VDSina)
	207957: true, // SERV.HOST
	209805: true, // SBCLOUD
	216334: true, // New Hosting Technologies
	215438: true, // a private person's own network (ANDREY LEBEDEV), not a provider
	328543: true, // Sun Network Company, registered in Africa
}

// GlobalpingProber measures reachability from probes in the target country and
// from a control group elsewhere.
type GlobalpingProber struct {
	Client *globalping.Client

	// Country is where the server needs to be reachable from, and Control a
	// country far from it. The defaults are Russia and Germany.
	Country string
	Control string

	// UDP says where the server answers over UDP, or false when it does not.
	// Without it the check is ping alone.
	UDP func(ctx context.Context) (UDPTarget, bool)

	// Atlas, when set, adds Red Atlas's points to the pool.
	Atlas AtlasAsker

	// Shuffle orders the home places before the first ones are taken, so that
	// rounds go round all of them. Nil means a random order.
	Shuffle func(n int, swap func(i, j int))
}

// NodeUDPTarget reads where the node answers the outside check from the
// node's status, for GlobalpingProber.UDP.
func NodeUDPTarget(host Host) func(ctx context.Context) (UDPTarget, bool) {
	return func(ctx context.Context) (UDPTarget, bool) {
		st, err := host.NodeStatus(ctx)
		if err != nil || st.Reach == nil {
			return UDPTarget{}, false
		}
		return UDPTarget{Port: st.Reach.Port, Name: st.Reach.Name, Want: node.ReachAnswer}, true
	}
}

// Reach implements Prober.
func (p *GlobalpingProber) Reach(ctx context.Context, ip string) (target, control Reach, err error) {
	d, err := p.ReachDetail(ctx, ip)
	if err != nil {
		return Reach{}, Reach{}, err
	}
	return d.Target, d.Control, nil
}

// ReachDetail implements DetailedProber.
func (p *GlobalpingProber) ReachDetail(ctx context.Context, ip string) (ExternalDetail, error) {
	gp := p.Client
	if gp == nil {
		gp = globalping.New()
	}
	country := orDefault(p.Country, "RU")

	// Red Atlas runs alongside and is waited for at the end.
	var atlas chan *AtlasDetail
	if p.Atlas != nil {
		atlas = make(chan *AtlasDetail, 1)
		go func() {
			actx, cancel := context.WithTimeout(ctx, atlasTimeout)
			defer cancel()
			atlas <- askAtlas(actx, p.Atlas, ip)
		}()
	}

	others := []globalping.Location{
		{Country: country, Tags: []string{globalping.TagDatacenter}, Limit: datacenterProbes},
		{Country: orDefault(p.Control, "DE"), Limit: controlProbes},
	}
	anyHome := globalping.Location{Country: country, Tags: []string{globalping.TagEyeball}, Limit: homeProbes}
	home, picked := []globalping.Location{anyHome}, false
	if probes, err := gp.Probes(ctx); err == nil {
		if places := pickHome(probes, country, homeProbes, p.Shuffle); len(places) > 0 {
			home, picked = places, true
		}
	}
	ping, err := gp.PingFrom(ctx, ip, append(home, others...))
	if err != nil && picked {
		// The places chosen may have gone offline since the list was read.
		ping, err = gp.PingFrom(ctx, ip, append([]globalping.Location{anyHome}, others...))
	}
	if err != nil {
		if atlas != nil {
			<-atlas
		}
		return ExternalDetail{}, err
	}

	var udp []globalping.Outcome
	note := ""
	if p.UDP != nil {
		if t, ok := p.UDP(ctx); ok {
			res, err := gp.AskSameProbes(ctx, ping.ID, ip, t.Port, t.Name, t.Want)
			if err != nil {
				note = "UDP не проверен: " + briefError(err)
			} else {
				udp = pairOutcomes(ping.Outcomes, res.Outcomes)
			}
		} else {
			note = "UDP не проверен: сервер не отвечает на проверку по UDP"
		}
	}
	d := judgeExternal(country, ping.Outcomes, udp)
	d.Note = note
	if atlas != nil {
		addAtlas(&d, <-atlas)
	}
	return d, nil
}

// pickHome chooses where the home probes are asked from: one probe per network
// and city, as many places as there are probes wanted, in the order shuffle
// leaves them. With fewer places than probes, the places with several probes
// give more.
func pickHome(probes []globalping.Probe, country string, n int, shuffle func(int, func(i, j int))) []globalping.Location {
	type place struct {
		asn  int
		city string
	}
	count := map[place]int{}
	var places []place
	for _, pr := range probes {
		if !strings.EqualFold(pr.Country, country) || probeGroup(country, pr) != "home" {
			continue
		}
		k := place{pr.ASN, pr.City}
		if count[k] == 0 {
			places = append(places, k)
		}
		count[k]++
	}
	// A stable order first, so that the shuffle alone decides.
	sort.Slice(places, func(i, j int) bool {
		if places[i].asn != places[j].asn {
			return places[i].asn < places[j].asn
		}
		return places[i].city < places[j].city
	})
	if shuffle == nil {
		shuffle = rand.Shuffle
	}
	shuffle(len(places), func(i, j int) { places[i], places[j] = places[j], places[i] })
	if len(places) > n {
		places = places[:n]
	}

	limits := make([]int, len(places))
	for left := n; left > 0; {
		gave := false
		for i, k := range places {
			if left > 0 && limits[i] < count[k] {
				limits[i]++
				left--
				gave = true
			}
		}
		if !gave {
			break
		}
	}
	out := make([]globalping.Location, len(places))
	for i, k := range places {
		out[i] = globalping.Location{Country: country, ASN: k.asn, City: k.city,
			Tags: []string{globalping.TagEyeball}, Limit: limits[i]}
	}
	return out
}

// askAtlas runs Red Atlas's live check and reads what it knows of the subnet.
// It never fails: what went wrong is in Err.
func askAtlas(ctx context.Context, a AtlasAsker, ip string) *AtlasDetail {
	d := &AtlasDetail{}
	if c, err := a.LiveCheck(ctx, ip); err != nil {
		d.Err = briefError(err)
	} else {
		d.Proto, d.Port, d.Cached = c.Proto, c.Port, c.Cached
		for _, pt := range c.RU {
			if hostingASNs[pt.ASN] {
				count(&d.DC, pt.OK)
			} else {
				count(&d.Home, pt.OK)
			}
		}
		for _, pt := range c.Control {
			count(&d.Control, pt.OK)
		}
		d.Registry = "нет"
		switch {
		case c.Registry.Blocked:
			d.Registry = "заблокирован"
		case c.Registry.Whitelisted():
			d.Registry = "в белом списке"
		}
		d.failed = atlasFailed(c)
	}
	if s, err := a.SubnetOf(ctx, ip); err == nil {
		d.Subnet = s.StatusText
		if s.Cut != nil {
			d.Cut, d.CutRed = s.Cut.Words(), s.Cut.Seen
		}
	}
	return d
}

func atlasFailed(c redatlas.Check) []string {
	var out []string
	for _, pt := range c.RU {
		if !pt.OK && !hostingASNs[pt.ASN] {
			out = append(out, fmt.Sprintf("AS%d %s: %s (атлас)", pt.ASN, pt.City, orDefault(c.Proto, "tcp")))
		}
	}
	return out
}

// addAtlas puts Red Atlas's points into the pool: its home points with the
// home probes and its points abroad with the control.
func addAtlas(d *ExternalDetail, a *AtlasDetail) {
	if a == nil {
		return
	}
	d.Atlas = a
	if a.Err != "" {
		return
	}
	home := Reach{Reached: d.home.Reached + a.Home[0], Total: d.home.Total + a.Home[1]}
	d.Target, d.Datacenters = home, false
	if home.Total < minHomeProbes {
		d.Target = Reach{Reached: home.Reached + d.dc.Reached, Total: home.Total + d.dc.Total}
		d.Datacenters = true
	}
	d.Control.Reached += a.Control[0]
	d.Control.Total += a.Control[1]
	d.Failed = append(d.Failed, a.failed...)
	sort.Strings(d.Failed)
}

// pairOutcomes lines the UDP answers up with the ping ones. Globalping returns
// the probes of a repeated measurement in the same order, but a probe that went
// away in between leaves a gap, so they are matched by who the probe is. A ping
// outcome with no partner gets a failed UDP outcome: the UDP question never got
// an answer from that place.
func pairOutcomes(ping, udp []globalping.Outcome) []globalping.Outcome {
	out := make([]globalping.Outcome, len(ping))
	used := make([]bool, len(udp))
	for i, p := range ping {
		out[i] = globalping.Outcome{Probe: p.Probe, Detail: "проба не ответила"}
		if i < len(udp) && !used[i] && sameProbe(p.Probe, udp[i].Probe) {
			out[i], used[i] = udp[i], true
			continue
		}
		for j, u := range udp {
			if !used[j] && sameProbe(p.Probe, u.Probe) {
				out[i], used[j] = u, true
				break
			}
		}
	}
	return out
}

func sameProbe(a, b globalping.Probe) bool {
	return a.ASN == b.ASN && a.City == b.City && a.Country == b.Country && a.Network == b.Network
}

// probeGroup says which group a probe belongs to.
func probeGroup(country string, p globalping.Probe) string {
	switch {
	case !strings.EqualFold(p.Country, country):
		return "abroad"
	case p.HasTag(globalping.TagEyeball) && !hostingASNs[p.ASN]:
		return "home"
	}
	return "datacenter"
}

// judgeExternal adds up the outcomes. udp is nil when the UDP question was not
// asked; otherwise it is lined up with ping.
func judgeExternal(country string, ping, udp []globalping.Outcome) ExternalDetail {
	d := ExternalDetail{UDP: udp != nil}
	var home, dc, abroad Reach
	for i, o := range ping {
		group := probeGroup(country, o.Probe)
		tally := map[string]*Tally{"home": &d.Home, "datacenter": &d.Datacenter, "abroad": &d.Abroad}[group]
		both := map[string]*Reach{"home": &home, "datacenter": &dc, "abroad": &abroad}[group]

		ok := o.OK
		count(&tally.ICMP, o.OK)
		var failed []string
		if !o.OK {
			failed = append(failed, "icmp")
		}
		if udp != nil {
			count(&tally.UDP, udp[i].OK)
			ok = ok && udp[i].OK
			if !udp[i].OK {
				failed = append(failed, "udp")
			}
		}
		both.Total++
		if ok {
			both.Reached++
		}
		if group == "home" && len(failed) > 0 {
			d.Failed = append(d.Failed, fmt.Sprintf("AS%d %s: %s", o.Probe.ASN, o.Probe.City, strings.Join(failed, "+")))
		}
	}
	sort.Strings(d.Failed)

	d.Target, d.Control = home, abroad
	d.home, d.dc = home, dc
	if home.Total < minHomeProbes {
		d.Target = Reach{Reached: home.Reached + dc.Reached, Total: home.Total + dc.Total}
		d.Datacenters = true
	}
	return d
}

func count(c *[2]int, ok bool) {
	c[1]++
	if ok {
		c[0]++
	}
}
