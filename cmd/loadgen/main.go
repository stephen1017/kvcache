// Command loadgen drives a mixed read/write workload against a running
// cache-server and reports throughput and latency percentiles.
package main

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// result collects one worker's latencies and outcome counts.
type result struct {
	reads, writes      []time.Duration
	hits, misses, errs int
}

// main parses flags, optionally prefills keys, runs the workers and prints a report.
func main() {
	target := flag.String("target", "http://127.0.0.1:8080", "base URL of the cache server")
	concurrency := flag.Int("c", 64, "number of concurrent workers")
	duration := flag.Duration("d", 10*time.Second, "test duration")
	numKeys := flag.Int("keys", 10000, "size of the key space")
	readRatio := flag.Float64("reads", 0.8, "fraction of requests that are reads")
	valueSize := flag.Int("value-size", 256, "value size in bytes")
	prefill := flag.Bool("prefill", true, "write every key once before measuring")
	flag.Parse()

	transport := &http.Transport{MaxIdleConns: *concurrency, MaxIdleConnsPerHost: *concurrency}
	client := &http.Client{Transport: transport, Timeout: 5 * time.Second}

	base := strings.TrimSuffix(*target, "/")
	urls := make([]string, *numKeys)
	for i := range urls {
		urls[i] = base + "/key-" + strconv.Itoa(i)
	}
	value := bytes.Repeat([]byte("x"), *valueSize)

	if *prefill {
		start := time.Now()
		if err := prefillKeys(client, urls, value, *concurrency); err != nil {
			fmt.Fprintln(os.Stderr, "prefill:", err)
			os.Exit(1)
		}
		fmt.Printf("prefilled %d keys in %v\n", len(urls), time.Since(start).Round(time.Millisecond))
	}

	ctx, cancel := context.WithTimeout(context.Background(), *duration)
	defer cancel()

	results := make([]result, *concurrency)
	var wg sync.WaitGroup
	start := time.Now()
	for w := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			worker(ctx, client, urls, value, *readRatio, uint64(w), &results[w])
		}()
	}
	wg.Wait()
	elapsed := time.Since(start)

	var total result
	for _, r := range results {
		total.reads = append(total.reads, r.reads...)
		total.writes = append(total.writes, r.writes...)
		total.hits += r.hits
		total.misses += r.misses
		total.errs += r.errs
	}
	n := len(total.reads) + len(total.writes)
	fmt.Printf("duration=%v concurrency=%d keys=%d reads=%.0f%% value=%dB\n",
		elapsed.Round(time.Millisecond), *concurrency, *numKeys, *readRatio*100, *valueSize)
	fmt.Printf("requests=%d throughput=%.0f req/s errors=%d\n", n, float64(n)/elapsed.Seconds(), total.errs)
	report("GET ", total.reads)
	fmt.Printf("      hits=%d misses=%d\n", total.hits, total.misses)
	report("POST", total.writes)
}

// prefillKeys writes every key once so reads hit, stopping at the first error.
func prefillKeys(client *http.Client, urls []string, value []byte, concurrency int) error {
	work := make(chan string)
	errC := make(chan error, concurrency)
	var wg sync.WaitGroup
	for range concurrency {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for u := range work {
				if _, err := post(client, u, value); err != nil {
					errC <- err
					return
				}
			}
		}()
	}
	var err error
loop:
	for _, u := range urls {
		select {
		case work <- u:
		case err = <-errC:
			break loop
		}
	}
	close(work)
	wg.Wait()
	if err == nil {
		select {
		case err = <-errC:
		default:
		}
	}
	return err
}

// worker issues random reads and writes in readRatio proportion until ctx ends.
func worker(ctx context.Context, client *http.Client, urls []string, value []byte, readRatio float64, seed uint64, res *result) {
	r := rand.New(rand.NewPCG(seed, uint64(time.Now().UnixNano())))
	for ctx.Err() == nil {
		u := urls[r.IntN(len(urls))]
		start := time.Now()
		if r.Float64() < readRatio {
			status, err := get(client, u)
			d := time.Since(start)
			switch {
			case err != nil:
				res.errs++
			case status == http.StatusOK:
				res.hits++
				res.reads = append(res.reads, d)
			case status == http.StatusNotFound:
				res.misses++
				res.reads = append(res.reads, d)
			default:
				res.errs++
			}
		} else {
			status, err := post(client, u, value)
			d := time.Since(start)
			if err != nil || status != http.StatusNoContent {
				res.errs++
				continue
			}
			res.writes = append(res.writes, d)
		}
	}
}

// get fetches url, drains the body and returns the status code.
func get(client *http.Client, url string) (int, error) {
	resp, err := client.Get(url)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	_, err = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode, err
}

// post writes value to url and returns an error unless the server answers 204.
func post(client *http.Client, url string, value []byte) (int, error) {
	resp, err := client.Post(url, "text/plain; charset=utf-8", bytes.NewReader(value))
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	_, err = io.Copy(io.Discard, resp.Body)
	if err == nil && resp.StatusCode != http.StatusNoContent {
		err = fmt.Errorf("POST %s: unexpected status %d", url, resp.StatusCode)
	}
	return resp.StatusCode, err
}

// report prints the count and latency percentiles for one request type.
func report(label string, lat []time.Duration) {
	if len(lat) == 0 {
		fmt.Printf("%s  n=0\n", label)
		return
	}
	slices.Sort(lat)
	pct := func(p float64) time.Duration { return lat[min(len(lat)-1, int(p*float64(len(lat))))] }
	fmt.Printf("%s  n=%d p50=%v p90=%v p99=%v p99.9=%v max=%v\n",
		label, len(lat), pct(0.50), pct(0.90), pct(0.99), pct(0.999), lat[len(lat)-1])
}
