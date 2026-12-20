package xray

import (
	"context"
	"math"
	"net"
	"testing"
	"time"

	statsService "github.com/xtls/xray-core/app/stats/command"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

type fakeStatsService struct {
	statsService.UnimplementedStatsServiceServer
	rounds [][]*statsService.Stat
	idx    int
}

func (f *fakeStatsService) QueryStats(context.Context, *statsService.QueryStatsRequest) (*statsService.QueryStatsResponse, error) {
	if f.idx >= len(f.rounds) {
		return &statsService.QueryStatsResponse{}, nil
	}
	stats := f.rounds[f.idx]
	f.idx++
	return &statsService.QueryStatsResponse{Stat: stats}, nil
}

func startFakeStatsController(t *testing.T, rounds [][]*statsService.Stat) *Controller {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	statsService.RegisterStatsServiceServer(srv, &fakeStatsService{rounds: rounds})
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(srv.Stop)

	conn, err := grpc.NewClient(ln.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	return &Controller{
		apiAddress:    ln.Addr().String(),
		conn:          conn,
		statsClient:   statsService.NewStatsServiceClient(conn),
		isConnected:   true,
		lastStats:     make(map[string]int64),
		lastSeenMap:   make(map[string]int64),
		clientSpeeds:  make(map[string]*ClientSpeed),
		inboundSpeeds: make(map[string]*ClientSpeed),
	}
}

func TestClientSpeedCaseInsensitiveNoDoubleDecay(t *testing.T) {
	c := &Controller{
		clientSpeeds: make(map[string]*ClientSpeed),
	}
	c.UpdateClientSpeed("Alice_2053", 5000, 10000, 2.5)

	up, down := c.GetClientSpeed("alice_2053")
	if up != 2000 || down != 4000 {
		t.Fatalf("expected (2000, 4000), got (%v, %v)", up, down)
	}

	// Simulate 3s idle and verify decay is applied once (0.35x), not twice (0.1225x)
	c.speedMu.Lock()
	c.clientSpeeds["alice_2053"].LastSeenTime = time.Now().Add(-3 * time.Second)
	c.speedMu.Unlock()

	c.DecayClientSpeeds(nil)
	up, down = c.GetClientSpeed("ALICE_2053")
	if math.Abs(up-700) > 1 || math.Abs(down-1400) > 1 {
		t.Fatalf("expected single decay (~700, ~1400), got (%v, %v)", up, down)
	}

	// Simulate active tick with mixed case email — must not decay
	c.UpdateClientSpeed("Alice_2053", 2500, 5000, 2.5)
	c.speedMu.Lock()
	c.clientSpeeds["alice_2053"].LastSeenTime = time.Now().Add(-3 * time.Second)
	c.speedMu.Unlock()
	c.DecayClientSpeeds([]string{"Alice_2053"})
	up, down = c.GetClientSpeed("alice_2053")
	if up != 1000 || down != 2000 {
		t.Fatalf("expected active mixed-case client not to decay (1000, 2000), got (%v, %v)", up, down)
	}

	// Simulate >6s idle — must zero out
	c.speedMu.Lock()
	c.clientSpeeds["alice_2053"].LastSeenTime = time.Now().Add(-7 * time.Second)
	c.speedMu.Unlock()
	c.DecayClientSpeeds(nil)
	up, down = c.GetClientSpeed("alice_2053")
	if up != 0 || down != 0 {
		t.Fatalf("expected zero speed after >6s idle, got (%v, %v)", up, down)
	}
}

func TestGetTrafficFirstEmptyPollDoesNotSwallowTraffic(t *testing.T) {
	c := startFakeStatsController(t, [][]*statsService.Stat{
		{}, // Initial poll when no traffic/stats exist yet
		{
			{Name: "user>>>user_2053>>>traffic>>>uplink", Value: 1000},
			{Name: "user>>>user_2053>>>traffic>>>downlink", Value: 5000},
			{Name: "inbound>>>in-2053>>>traffic>>>uplink", Value: 1200},
			{Name: "inbound>>>in-2053>>>traffic>>>downlink", Value: 5200},
		},
		{
			{Name: "user>>>user_2053>>>traffic>>>uplink", Value: 3000},
			{Name: "user>>>user_2053>>>traffic>>>downlink", Value: 9000},
			{Name: "inbound>>>in-2053>>>traffic>>>uplink", Value: 3200},
			{Name: "inbound>>>in-2053>>>traffic>>>downlink", Value: 9200},
		},
	})

	// Round 1: empty baseline
	in1, cl1, _, err := c.GetTraffic()
	if err != nil {
		t.Fatal(err)
	}
	if len(in1) != 0 || len(cl1) != 0 {
		t.Fatalf("expected empty round 1, got in=%v cl=%v", in1, cl1)
	}

	// Round 2: must NOT be swallowed as baseline
	in2, cl2, _, err := c.GetTraffic()
	if err != nil {
		t.Fatal(err)
	}
	if len(cl2) != 1 || cl2[0].Up != 1000 || cl2[0].Down != 5000 {
		t.Fatalf("expected round 2 client delta (1000, 5000), got %+v", cl2)
	}
	if len(in2) != 1 || in2[0].Up != 1200 || in2[0].Down != 5200 {
		t.Fatalf("expected round 2 inbound delta (1200, 5200), got %+v", in2)
	}

	// Round 3: incremental delta
	_, cl3, _, err := c.GetTraffic()
	if err != nil {
		t.Fatal(err)
	}
	if len(cl3) != 1 || cl3[0].Up != 2000 || cl3[0].Down != 4000 {
		t.Fatalf("expected round 3 client delta (2000, 4000), got %+v", cl3)
	}
}

func TestGetTrafficFreshStartCountsImmediatelyAndHandlesRestart(t *testing.T) {
	c := startFakeStatsController(t, [][]*statsService.Stat{
		{
			{Name: "user>>>u1>>>traffic>>>downlink", Value: 4096},
		},
		{
			{Name: "user>>>u1>>>traffic>>>downlink", Value: 1024}, // Xray restarted and counter reset
		},
	})
	c.ResetStatsBaseline()

	_, cl1, _, err := c.GetTraffic()
	if err != nil {
		t.Fatal(err)
	}
	if len(cl1) != 1 || cl1[0].Down != 4096 {
		t.Fatalf("expected fresh-start delta 4096, got %+v", cl1)
	}

	_, cl2, _, err := c.GetTraffic()
	if err != nil {
		t.Fatal(err)
	}
	if len(cl2) != 1 || cl2[0].Down != 1024 {
		t.Fatalf("expected post-restart delta 1024, got %+v", cl2)
	}
}
