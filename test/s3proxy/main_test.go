package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

func TestProxyRecordsRequestAndResponseBytes(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(request.Body)
		writer.WriteHeader(http.StatusCreated)
		_, _ = writer.Write(body)
	}))
	defer upstream.Close()

	target, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}

	counters := newCounters()
	proxy := httptest.NewServer(newProxy(target, counters))
	defer proxy.Close()

	request, err := http.NewRequest(http.MethodPut, proxy.URL+"/warehouse/key", bytes.NewReader([]byte("abc")))
	if err != nil {
		t.Fatal(err)
	}

	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}

	body, _ := io.ReadAll(response.Body)
	_ = response.Body.Close()

	if string(body) != "abc" || response.StatusCode != http.StatusCreated {
		t.Fatalf("unexpected response: %d %q", response.StatusCode, body)
	}

	stats := counters.fullSnapshot()
	if stats.Requests != 1 || stats.BytesIn != 3 || stats.BytesOut != 3 || stats.Errors != 0 {
		t.Fatalf("unexpected stats: %+v", stats)
	}

	method := stats.Methods[http.MethodPut]
	if method.Requests != 1 || method.BytesIn != 3 || method.BytesOut != 3 {
		t.Fatalf("unexpected PUT stats: %+v", method)
	}

	if stats.StatusCounts["201"] != 1 {
		t.Fatalf("status counts = %v", stats.StatusCounts)
	}
}

func TestProxyCountsServerErrors(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		http.Error(writer, "unavailable", http.StatusServiceUnavailable)
	}))
	defer upstream.Close()

	target, _ := url.Parse(upstream.URL)
	counters := newCounters()
	proxy := httptest.NewServer(newProxy(target, counters))
	defer proxy.Close()

	response, err := http.Get(proxy.URL + "/warehouse/missing")
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()

	stats := counters.fullSnapshot()
	if stats.Requests != 1 || stats.Errors != 1 || stats.BytesOut == 0 {
		t.Fatalf("unexpected stats: %+v", stats)
	}

	counters.reset()
	if reset := counters.fullSnapshot(); reset.Requests != 0 {
		t.Fatalf("reset left data: %+v", reset)
	} else if _, ok := reset.Methods["GET"]; ok {
		t.Fatalf("reset left method data: %+v", reset.Methods)
	}
}
