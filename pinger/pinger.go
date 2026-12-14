// Package pinger runs the background loop that probes every configured
// channel IP on an interval and records the round-trip latency.
package pinger

import (
	"context"
	"fmt"
	"log"
	"net"
	"strings"
	"sync"
	"time"

	"mslatencytracker/config"
	"mslatencytracker/store"
)

// gamePort is the TCP port MapleStory channel servers listen on. The latency
// probe times a TCP handshake against it because the servers drop ICMP; the
// handshake is exactly one network round trip, and it measures the same path
// the game client uses.
const gamePort = "8585"

// pingOnce times a TCP handshake to a single IP and returns the round-trip
// time in milliseconds.
//
// On any failure it returns -1 (the agreed "unreachable" sentinel) so the API
// can still report that the channel was checked but did not respond.
func pingOnce(ip string, timeout time.Duration) float64 {
	start := time.Now()
	conn, err := net.DialTimeout("tcp", net.JoinHostPort(ip, gamePort), timeout)
	if err != nil {
		return -1.0
	}
	elapsed := time.Since(start)
	conn.Close()

	return float64(elapsed.Microseconds()) / 1000.0
}

// pingAllChannels pings every configured channel of every world in parallel,
// waits for all of them to finish, then records the whole cycle as one batch
// (a single multi-row INSERT).
func pingAllChannels(ctx context.Context, s *store.Store, timeout time.Duration) {
	// One shared timestamp for the whole cycle, so all readings from this
	// pass line up on the same x-axis value in charts.
	timestamp := time.Now().UnixMilli()

	// One slot per channel, all in place before any goroutine starts; each
	// goroutine writes only its own slot, so the WaitGroup is the only
	// synchronization needed.
	var samples []store.LatencySample
	for _, w := range config.WorldOrder {
		for i := range config.Servers[w] {
			samples = append(samples, store.LatencySample{World: w, Channel: i + 1, Timestamp: timestamp})
		}
	}

	var wg sync.WaitGroup
	for i := range samples {
		sample := &samples[i]
		wg.Go(func() {
			ip := config.Servers[sample.World][sample.Channel-1]
			sample.LatencyMs = pingOnce(ip, timeout)
		})
	}
	wg.Wait()

	// Bound the insert so a wedged database can't stall the worker forever
	// and stop all future ping cycles.
	insertCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	s.RecordLatencyBatch(insertCtx, samples)

	// One summary line per cycle; a line per failed channel would flood the
	// log whenever a whole world is down.
	var failed []string
	for _, sample := range samples {
		if sample.LatencyMs < 0 {
			failed = append(failed, fmt.Sprintf("%s/%d", sample.World, sample.Channel))
		}
	}
	switch len(failed) {
	case 0:
		log.Printf("Ping cycle complete: %d servers, all reachable.", len(samples))
		return
	case len(samples):
		// Usually our own network or game-wide maintenance, not 130 outages.
		log.Printf("Ping cycle complete: all %d servers unreachable.", len(samples))
		return
	}
	log.Printf("Ping cycle complete: %d servers, %d unreachable: %s",
		len(samples), len(failed), strings.Join(failed, " "))
}

// Start launches the ping worker in the background and returns immediately.
// The worker stops when ctx is cancelled.
func Start(ctx context.Context, s *store.Store, interval, timeout time.Duration) {
	log.Printf("PingWorker starting. Interval: %s", interval)

	go func() {
		// Run one cycle right away so we have data without waiting a full
		// interval, then settle into the periodic schedule.
		pingAllChannels(ctx, s, timeout)

		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				pingAllChannels(ctx, s, timeout)
			}
		}
	}()
}
