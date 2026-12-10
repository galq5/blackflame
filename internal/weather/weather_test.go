package weather

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestGetCachesSuccessAndFailure(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_, _ = w.Write([]byte(`{
			"current":{"temperature_2m":20,"relative_humidity_2m":50,"apparent_temperature":19,"is_day":1,"weather_code":0,"wind_speed_10m":5},
			"daily":{"weather_code":[0],"temperature_2m_max":[25],"temperature_2m_min":[10]}
		}`))
	}))
	defer server.Close()

	client := New()
	client.baseURL = server.URL
	first, err := client.Get(context.Background(), 1, 2, "metric", "Home")
	if err != nil {
		t.Fatal(err)
	}
	second, err := client.Get(context.Background(), 1, 2, "metric", "Home")
	if err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 1 {
		t.Fatalf("expected one upstream request, got %d", requests.Load())
	}
	if first.Temperature != 20 || second.High != 25 || second.Low != 10 {
		t.Fatalf("unexpected weather data: %+v %+v", first, second)
	}

	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.Error(w, "boom", http.StatusBadGateway)
	}))
	defer failing.Close()
	client.baseURL = failing.URL
	if _, err := client.Get(context.Background(), 3, 4, "metric", "Broken"); err == nil {
		t.Fatal("expected an error")
	}
	before := requests.Load()
	if _, err := client.Get(context.Background(), 3, 4, "metric", "Broken"); err == nil {
		t.Fatal("expected the cached error")
	}
	if requests.Load() != before {
		t.Fatal("failed weather requests were not cached")
	}
}
