package watch

import (
	"encoding/json"
	"testing"

	"github.com/leof28/hardlinkerr/internal/library"
	"github.com/leof28/hardlinkerr/internal/seerr"
	"github.com/leof28/hardlinkerr/internal/tracearr"
)

func play(id string, tmdb int, user string, pct float64, watched bool, start string, durMin int64) tracearr.Play {
	p := tracearr.Play{ID: id, MediaType: "movie", TMDBID: tracearr.Int64(tmdb), Percent: tracearr.Float(pct), Watched: watched,
		StartedAt: start, StoppedAt: start, DurationMs: tracearr.Int64(durMin * 60000), Device: "Apple TV", Player: "Swiftfin"}
	p.User.ID = user
	return p
}

func TestAggregate(t *testing.T) {
	ids := []tracearr.Identity{
		{ID: "u-leo", Username: "leo", IdentityName: "Léo", Accounts: []tracearr.Account{{ExternalUserID: "ABCD-1234", Username: "leo"}}},
		{ID: "u-paul", Username: "paul", Accounts: []tracearr.Account{{ExternalUserID: "ffff", Username: "Paulo"}}},
	}
	plays := []tracearr.Play{
		play("1", 100, "u-leo", 42, false, "2026-12-01T20:00:00Z", 50),  // abandoned…
		play("2", 100, "u-leo", 97, true, "2026-12-03T20:00:00Z", 70),   // …then finished
		play("3", 100, "u-paul", 30, false, "2026-12-02T20:00:00Z", 35), // Paul abandoned
		play("4", 200, "u-paul", 2, false, "2026-12-02T21:00:00Z", 3),   // quick look
		play("5", 0, "u-paul", 50, false, "2026-12-02T21:00:00Z", 3),    // unidentified: skipped
	}
	reqs := []seerr.Request{
		{ID: 1, Status: 2, CreatedAt: "2026-11-20T10:00:00Z", RequestedBy: seerr.User{ID: 7, JellyfinUserID: "abcd1234"}},
		{ID: 2, Status: 2, CreatedAt: "2026-11-21T10:00:00Z", RequestedBy: seerr.User{ID: 8, JellyfinUsername: "paulo"}},
		{ID: 3, Status: 3, CreatedAt: "2026-11-01T10:00:00Z", RequestedBy: seerr.User{ID: 9, Username: "x"}},
		{ID: 4, Status: 2, CreatedAt: "2026-11-22T10:00:00Z", RequestedBy: seerr.User{ID: 10, Username: "stranger"}},
	}
	reqs[0].Media.TMDBID = 100
	reqs[1].Media.TMDBID = 200
	reqs[2].Media.TMDBID = 200 // declined, older: ignored
	reqs[3].Media.TMDBID = 300

	got := Aggregate(plays, ids, reqs)
	m := got[100]
	if m.Completed != 1 || m.LastSeen == 0 {
		t.Fatalf("completed: %+v", m)
	}
	if m.Plays != 3 || len(m.Viewers) != 2 || m.WatchMs != (50+70+35)*60000 {
		t.Fatalf("movie 100: %+v", m)
	}
	if m.State() != library.WatchSeen || m.RequesterState() != library.WatchSeen {
		t.Fatalf("100 states: %s / %s", m.State(), m.RequesterState())
	}
	for _, v := range m.Viewers {
		if v.UserID == "u-paul" && !v.Abandoned() {
			t.Fatal("paul should be abandoned")
		}
		if v.UserID == "u-leo" && (v.Name != "Léo" || v.Plays != 2 || !v.Watched || v.Abandoned()) {
			t.Fatalf("leo viewer: %+v", v)
		}
	}
	m2 := got[200]
	if m2.State() != library.WatchNone || m2.Requester == nil || m2.Requester.UserID != "u-paul" {
		t.Fatalf("200: state=%s req=%+v", m2.State(), m2.Requester)
	}
	if m2.RequesterState() != library.WatchNone {
		t.Fatalf("200 requester state %s", m2.RequesterState())
	}
	m3 := got[300]
	if m3 == nil || m3.Requester == nil || m3.Requester.Matched || m3.Requester.Name != "stranger" || m3.RequesterState() != "" {
		t.Fatalf("300: %+v", m3)
	}
	if _, ok := got[0]; ok {
		t.Fatal("tmdb 0 must be skipped")
	}
}

func TestMergeKeepsMax(t *testing.T) {
	old := play("1", 1, "u", 80, true, "2026-12-01T20:00:00Z", 90)
	nw := play("1", 1, "u", 60, false, "2026-12-02T20:00:00Z", 20)
	m := merge(old, nw)
	if m.DurationMs != 90*60000 || m.Percent != 80 || !m.Watched || m.StartedAt != old.StartedAt {
		t.Fatalf("%+v", m)
	}
}

func TestPlayAcceptsStringNumbers(t *testing.T) {
	raw := `{"id":"x","media_type":"movie","tmdb_id":"27205","year":2010,"duration_ms":"5400000","progress_ms":"5300000",
	"total_duration_ms":"5500000","percent_complete":"96.4","watched":true,"started_at":"2026-12-01T20:00:00.000Z","stopped_at":null,
	"user":{"id":"u","username":"leo"}}`
	var p tracearr.Play
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		t.Fatal(err)
	}
	if p.TMDBID != 27205 || p.DurationMs != 5400000 || p.ProgressMs != 5300000 || p.Percent != 96.4 {
		t.Fatalf("%+v", p)
	}
	var q tracearr.Play
	if err := json.Unmarshal([]byte(`{"progress_ms":null,"duration_ms":120000,"percent_complete":null}`), &q); err != nil || q.DurationMs != 120000 {
		t.Fatalf("%v %+v", err, q)
	}
}
