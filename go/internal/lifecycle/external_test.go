package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"awgrotator/internal/globalping"
	"awgrotator/internal/node"
	"awgrotator/internal/redatlas"
)

func probe(country string, asn int, city string, tags ...string) globalping.Probe {
	return globalping.Probe{Country: country, ASN: asn, City: city, Network: "net" + city, Tags: tags}
}

func outcome(p globalping.Probe, ok bool) globalping.Outcome {
	return globalping.Outcome{Probe: p, OK: ok}
}

var (
	rostelecom = probe("RU", 12389, "Kostroma", globalping.TagEyeball)
	beeline    = probe("RU", 3216, "Ufa", globalping.TagEyeball)
	domru      = probe("RU", 52207, "Tula", globalping.TagEyeball)
	timeweb    = probe("RU", 9123, "Moscow", globalping.TagEyeball) // a hoster tagged as home
	selectel   = probe("RU", 49505, "Moscow", globalping.TagDatacenter)
	frankfurt  = probe("DE", 24940, "Frankfurt", globalping.TagDatacenter)
	berlin     = probe("DE", 3320, "Berlin", globalping.TagEyeball)
)

func TestTheVerdictRestsOnHomeNetworksAndBothKindsOfTraffic(t *testing.T) {
	ping := []globalping.Outcome{
		outcome(rostelecom, true), outcome(beeline, true), outcome(domru, true),
		outcome(timeweb, true), outcome(selectel, true),
		outcome(frankfurt, true), outcome(berlin, true),
	}
	udp := []globalping.Outcome{
		outcome(rostelecom, false), outcome(beeline, false), outcome(domru, true),
		outcome(timeweb, true), outcome(selectel, true),
		outcome(frankfurt, true), outcome(berlin, true),
	}
	d := judgeExternal("RU", ping, udp)
	if d.Target != (Reach{1, 3}) || d.Control != (Reach{2, 2}) || d.Datacenters || !d.UDP {
		t.Fatalf("%+v", d)
	}
	if d.Home.ICMP != [2]int{3, 3} || d.Home.UDP != [2]int{1, 3} {
		t.Errorf("home %+v", d.Home)
	}
	if d.Datacenter.ICMP != [2]int{2, 2} {
		t.Errorf("the hoster belongs with the datacenters: %+v", d.Datacenter)
	}
	if !slices.Equal(d.Failed, []string{"AS12389 Kostroma: udp", "AS3216 Ufa: udp"}) {
		t.Errorf("failed %v", d.Failed)
	}
	for i := 0; i < 3; i++ {
		udp[i].OK = false
	}
	if d := judgeExternal("RU", ping, udp); Classify(d.Target, d.Control) != Bad {
		t.Fatalf("home networks all cut off is a block: %+v", d)
	}
}

func TestTooFewHomeProbesLeanOnTheDatacenters(t *testing.T) {
	ping := []globalping.Outcome{outcome(rostelecom, false), outcome(selectel, true), outcome(timeweb, true), outcome(frankfurt, true)}
	d := judgeExternal("RU", ping, nil)
	if !d.Datacenters || d.Target != (Reach{2, 3}) || d.UDP {
		t.Fatalf("%+v", d)
	}
}

func TestUDPAnswersAreMatchedToTheirProbesEvenWithAGap(t *testing.T) {
	ping := []globalping.Outcome{outcome(rostelecom, true), outcome(beeline, true), outcome(domru, true)}
	udp := []globalping.Outcome{outcome(rostelecom, true), outcome(domru, true)}
	got := pairOutcomes(ping, udp)
	if !got[0].OK || got[1].OK || !got[2].OK || got[2].Probe.City != "Tula" {
		t.Fatalf("%+v", got)
	}
}

func TestTheUDPTargetComesFromTheNodesStatus(t *testing.T) {
	r := newRig(t)
	target := NodeUDPTarget(r.host)
	r.host.status = node.Status{UpdatedAt: r.clock.Now(), Reach: &node.ReachStatus{Port: 52886, Name: "abc.example.com"}}
	got, ok := target(context.Background())
	if !ok || got.Port != 52886 || got.Want != node.ReachAnswer {
		t.Fatalf("%+v %v", got, ok)
	}
}

func TestAClientKnockingWithoutGettingInIsRecorded(t *testing.T) {
	r := newRig(t)
	rev := &fakeReverse{report: report(true, true)}
	started := r.clock.Now().Add(-time.Hour)
	set := func(answered uint64, stuck, up int) {
		st := node.Status{UpdatedAt: r.clock.Now(), StartedAt: started,
			Handshakes: &node.HandshakeStats{Answered: answered, Stuck: stuck}}
		for i := 0; i < 2; i++ {
			p := node.PeerStatus{LastHandshake: r.clock.Now().Add(-time.Hour)}
			if i < up {
				p.LastHandshake = r.clock.Now()
			}
			st.Peers = append(st.Peers, p)
		}
		r.host.status = st
	}
	set(100, 0, 2)
	m, log := watched(t, r, rev)
	tick(t, m)
	for _, step := range []struct {
		answered  uint64
		stuck, up int
	}{{130, 0, 2}, {190, 2, 0}, {200, 2, 0}} {
		r.clock.Advance(2*time.Minute + time.Second)
		set(step.answered, step.stuck, step.up)
		tick(t, m)
	}
	got := samplesOf(t, log)
	if len(got) != 4 || got[0].Peers.Knocks != nil {
		t.Fatalf("%d lines, first %+v", len(got), got[0].Peers)
	}
	for i, w := range []int{30, 60, 10} {
		if k := got[i+1].Peers.Knocks; k == nil || *k != w {
			t.Errorf("line %d: knocks %v, want %d", i+1, k, w)
		}
	}
	var clients []string
	for _, c := range m.watch.changes {
		if c.What == "clients" {
			clients = append(clients, c.To)
		}
	}
	if !slices.Equal(clients, []string{"knocking"}) {
		t.Errorf("changes %v", clients)
	}
}

func identity(int, func(i, j int)) {}

func TestHomeProbesAreAskedForByPlaceWithoutTheHosters(t *testing.T) {
	probes := []globalping.Probe{
		rostelecom, rostelecom, beeline, domru, timeweb, selectel, frankfurt, berlin,
		probe("RU", 215438, "Moscow", globalping.TagEyeball), // a private person's network
	}
	got := pickHome(probes, "RU", 12, identity)
	want := []globalping.Location{
		{Country: "RU", ASN: 3216, City: "Ufa", Tags: []string{globalping.TagEyeball}, Limit: 1},
		{Country: "RU", ASN: 12389, City: "Kostroma", Tags: []string{globalping.TagEyeball}, Limit: 2},
		{Country: "RU", ASN: 52207, City: "Tula", Tags: []string{globalping.TagEyeball}, Limit: 1},
	}
	if len(got) != len(want) {
		t.Fatalf("%+v", got)
	}
	for i := range want {
		g, w := got[i], want[i]
		if g.Country != w.Country || g.ASN != w.ASN || g.City != w.City || g.Limit != w.Limit || !slices.Equal(g.Tags, w.Tags) {
			t.Errorf("place %d: %+v, want %+v", i, g, w)
		}
	}

	// With more places than probes wanted, one probe each from as many.
	if got := pickHome(probes, "RU", 2, identity); len(got) != 2 || got[0].Limit != 1 || got[1].Limit != 1 {
		t.Errorf("two of three places: %+v", got)
	}
	if got := pickHome([]globalping.Probe{timeweb, frankfurt}, "RU", 12, identity); len(got) != 0 {
		t.Errorf("no home places: %+v", got)
	}
}

func TestRedAtlasPointsJoinThePool(t *testing.T) {
	ping := []globalping.Outcome{
		outcome(rostelecom, true), outcome(beeline, true), outcome(domru, true),
		outcome(selectel, true), outcome(frankfurt, true), outcome(berlin, true),
	}
	udp := []globalping.Outcome{
		outcome(rostelecom, false), outcome(beeline, true), outcome(domru, true),
		outcome(selectel, true), outcome(frankfurt, true), outcome(berlin, true),
	}
	d := judgeExternal("RU", ping, udp)
	a := &AtlasDetail{Home: [2]int{0, 1}, DC: [2]int{2, 2}, Control: [2]int{1, 1},
		failed: []string{"AS8359 Новосибирск: tcp (атлас)"}}
	addAtlas(&d, a)
	if d.Target != (Reach{2, 4}) || d.Control != (Reach{3, 3}) || d.Datacenters || d.Atlas != a {
		t.Fatalf("%+v", d)
	}
	if !slices.Equal(d.Failed, []string{"AS12389 Kostroma: udp", "AS8359 Новосибирск: tcp (атлас)"}) {
		t.Errorf("failed %v", d.Failed)
	}

	// Red Atlas's home points can make up for too few home probes.
	d = judgeExternal("RU", []globalping.Outcome{outcome(rostelecom, false), outcome(selectel, true), outcome(frankfurt, true)}, nil)
	if !d.Datacenters {
		t.Fatalf("%+v", d)
	}
	addAtlas(&d, &AtlasDetail{Home: [2]int{0, 2}, Control: [2]int{1, 1}})
	if d.Datacenters || d.Target != (Reach{0, 3}) || Classify(d.Target, d.Control) != Bad {
		t.Fatalf("with Red Atlas: %+v", d)
	}

	// When it did not answer, it changes nothing but the record.
	d = judgeExternal("RU", ping, udp)
	before := d.Target
	addAtlas(&d, &AtlasDetail{Err: "лимит"})
	if d.Target != before || d.Atlas == nil {
		t.Fatalf("%+v", d)
	}
}

type fakeAtlas struct {
	check  redatlas.Check
	subnet redatlas.Subnet
	err    error
}

func (f *fakeAtlas) LiveCheck(context.Context, string) (redatlas.Check, error) { return f.check, f.err }
func (f *fakeAtlas) SubnetOf(context.Context, string) (redatlas.Subnet, error) {
	return f.subnet, nil
}

// stubGlobalping answers the probe list, a ping measurement and the UDP one.
// placesRefused makes a ping that names networks fail, as when the probes
// picked went away.
func stubGlobalping(t *testing.T, placesRefused bool) (*globalping.Client, *[]string) {
	t.Helper()
	var posted []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/probes":
			_, _ = w.Write([]byte(`[
 {"location":{"country":"RU","city":"Kostroma","asn":12389,"network":"Rostelecom"},"tags":["eyeball-network"]},
 {"location":{"country":"RU","city":"Moscow","asn":9123,"network":"Timeweb"},"tags":["eyeball-network"]},
 {"location":{"country":"DE","city":"Berlin","asn":3320,"network":"DTAG"},"tags":["eyeball-network"]}]`))
		case r.Method == http.MethodPost:
			raw, _ := io.ReadAll(r.Body)
			posted = append(posted, string(raw))
			if placesRefused && strings.Contains(string(raw), `"asn"`) {
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = w.Write([]byte(`{"error":{"type":"no_probes_found"}}`))
				return
			}
			id := "p1"
			if strings.Contains(string(raw), `"dns"`) {
				id = "u1"
			}
			_, _ = w.Write([]byte(`{"id":"` + id + `"}`))
		case r.URL.Path == "/measurements/p1":
			_, _ = w.Write([]byte(`{"id":"p1","status":"finished","results":[
 {"probe":{"city":"Kostroma","country":"RU","network":"Rostelecom","asn":12389,"tags":["eyeball-network"]},"result":{"status":"finished","stats":{"loss":0,"avg":50}}},
 {"probe":{"city":"Berlin","country":"DE","network":"DTAG","asn":3320},"result":{"status":"finished","stats":{"loss":0,"avg":20}}}]}`))
		case r.URL.Path == "/measurements/u1":
			_, _ = w.Write([]byte(`{"id":"u1","status":"finished","results":[
 {"probe":{"city":"Kostroma","country":"RU","network":"Rostelecom","asn":12389},"result":{"status":"finished","answers":[{"value":"192.0.2.1"}]}},
 {"probe":{"city":"Berlin","country":"DE","network":"DTAG","asn":3320},"result":{"status":"finished","answers":[{"value":"192.0.2.1"}]}}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return globalping.NewAt(srv.URL), &posted
}

func TestTheCheckAsksPlacesAndRedAtlasTogether(t *testing.T) {
	gp, posted := stubGlobalping(t, false)
	atlas := &fakeAtlas{
		check: redatlas.Check{Proto: "tcp", Port: 22,
			RU:      []redatlas.Point{{ASN: 8359, City: "Новосибирск", OK: true}, {ASN: 9123, City: "Москва", OK: true}},
			Control: []redatlas.Point{{OK: true}}, Registry: redatlas.Registry{Blocked: true}},
		subnet: redatlas.Subnet{StatusText: "Открывается из России", Cut: &redatlas.Cut{Seen: true, Red: "С МТС режет."}},
	}
	p := &GlobalpingProber{Client: gp, Atlas: atlas, Shuffle: identity,
		UDP: func(context.Context) (UDPTarget, bool) {
			return UDPTarget{Port: 5, Name: "x.example.com", Want: "192.0.2.1"}, true
		}}
	d, err := p.ReachDetail(context.Background(), "203.0.113.9")
	if err != nil {
		t.Fatal(err)
	}
	var first struct {
		Locations []globalping.Location `json:"locations"`
	}
	if err := json.Unmarshal([]byte((*posted)[0]), &first); err != nil {
		t.Fatal(err)
	}
	home := first.Locations[0]
	if len(first.Locations) != 3 || home.ASN != 12389 || home.City != "Kostroma" || home.Limit != 1 {
		t.Fatalf("places asked: %s", (*posted)[0])
	}
	if d.Target != (Reach{2, 2}) || d.Control != (Reach{2, 2}) {
		t.Fatalf("pool %+v / %+v", d.Target, d.Control)
	}
	a := d.Atlas
	if a == nil || a.Home != [2]int{1, 1} || a.DC != [2]int{1, 1} || a.Registry != "заблокирован" ||
		!a.CutRed || a.Cut != "С МТС режет." || a.Subnet != "Открывается из России" {
		t.Fatalf("atlas %+v", a)
	}
}

func TestPlacesGoneAwayFallBackToAnyHomeProbes(t *testing.T) {
	gp, posted := stubGlobalping(t, true)
	p := &GlobalpingProber{Client: gp, Atlas: &fakeAtlas{err: errors.New("down")}, Shuffle: identity}
	d, err := p.ReachDetail(context.Background(), "203.0.113.9")
	if err != nil {
		t.Fatal(err)
	}
	if len(*posted) != 2 || strings.Contains((*posted)[1], `"asn"`) {
		t.Fatalf("posted %v", *posted)
	}
	if d.Target != (Reach{1, 1}) || d.Atlas == nil || d.Atlas.Err == "" {
		t.Fatalf("%+v", d)
	}
}
