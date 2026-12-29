package discovery

import (
	"net"
	"strings"
	"testing"
	"time"

	"github.com/eWloYW8/GraphWAN/internal/model"
)

func TestInterfaceEndpointsInvalidZoneFallsBackToIndex(t *testing.T) {
	ifaces := []net.Interface{
		{Index: 2, Name: "eth0", Flags: net.FlagUp},
		{Index: 5, Name: "Ethernet 2", Flags: net.FlagUp},
		{Index: 7, Name: "Ethernet #2", Flags: net.FlagUp},
		{Index: 9, Name: "NIC [1]", Flags: net.FlagUp},
		{Index: 11, Name: "eth@0", Flags: net.FlagUp},
		{Index: 13, Name: "eth%20a", Flags: net.FlagUp},
		{Index: 15, Name: "eth]:1234#x", Flags: net.FlagUp},
		{Index: 17, Name: "eth]:1234/x", Flags: net.FlagUp},
		{Index: 19, Name: "eth]:1234?x", Flags: net.FlagUp},
		{Index: 21, Name: strings.Repeat("a", 2100), Flags: net.FlagUp},
	}
	physical := map[int]bool{2: true, 5: true, 7: true, 9: true, 11: true, 13: true, 15: true, 17: true, 19: true, 21: true}
	addr := &net.IPNet{IP: net.ParseIP("fe80::1"), Mask: net.CIDRMask(64, 128)}
	endpoints, err := interfaceEndpoints([]byte("identity"), 24752, ifaces, physical, func(net.Interface) ([]net.Addr, error) {
		return []net.Addr{addr}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(endpoints) != len(ifaces)*2 {
		t.Fatalf("got %d endpoints, want %d", len(endpoints), len(ifaces)*2)
	}
	byURL := map[string]bool{}
	for _, ep := range endpoints {
		if err := ep.Validate(); err != nil {
			t.Fatalf("discovered endpoint %q failed Validate: %v", ep.URL, err)
		}
		byURL[ep.URL] = true
	}
	for _, want := range []string{
		"udp://[fe80::1%25eth0]:24752",
		"udp://[fe80::1%25Ethernet%202]:24752",
		"udp://[fe80::1%257]:24752",
		"udp://[fe80::1%259]:24752",
		"udp://[fe80::1%2511]:24752",
		"udp://[fe80::1%25eth%2520a]:24752",
		"udp://[fe80::1%2515]:24752",
		"udp://[fe80::1%2517]:24752",
		"udp://[fe80::1%2519]:24752",
		"udp://[fe80::1%2521]:24752",
	} {
		if !byURL[want] {
			t.Fatalf("missing expected endpoint %q in %v", want, byURL)
		}
	}
	for u := range byURL {
		if strings.Contains(u, "%23") || strings.Contains(u, "%40") || strings.Contains(u, "[1]") || strings.Contains(u, "1234") {
			t.Fatalf("unexpected unparseable zone in %q", u)
		}
	}
}

func TestObservedLeasePublication(t *testing.T) {
	start := time.Unix(1000, 0)
	prior := model.Endpoint{ID: "mapping", URL: "udp://192.0.2.1:24752", Transport: model.UDP, Source: model.Observed, ExpiresAt: start.Add(ObservedLifetime)}
	for _, seconds := range []int{20, 59, 60, 120, 140} {
		now := start.Add(time.Duration(seconds) * time.Second)
		fresh := prior
		fresh.ExpiresAt = now.Add(ObservedLifetime)
		out := CoalesceEndpoints([]model.Endpoint{prior}, []model.Endpoint{fresh}, now)
		want := fresh.ExpiresAt
		if seconds < 60 {
			want = prior.ExpiresAt
		}
		if out[0].ExpiresAt != want {
			t.Fatalf("incorrect lease at %ds", seconds)
		}
	}
	shortened := start.Add(time.Minute)
	if PublishedExpiry(prior.ExpiresAt, shortened, start) != shortened {
		t.Fatal("extended shortened observation")
	}
	if len(CoalesceEndpoints([]model.Endpoint{prior}, nil, start)) != 0 {
		t.Fatal("retained removed endpoint")
	}
}
