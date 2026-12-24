package store

import (
	"testing"
	"time"
)

func TestResolveWatchDefaultsAndValidation(t *testing.T) {
	settings, err := ResolveWatch(Config{})
	if err != nil {
		t.Fatal(err)
	}
	if settings.Interval != 2*time.Minute || settings.Who != "mine" || settings.Debounce != 5*time.Minute || settings.MaxJobs != 2 || settings.JobTimeout != 45*time.Minute || settings.MaxRetries != DefaultWatchMaxRetries || settings.PerHour != 3 || settings.PerDay != 20 || settings.KeepDays != 14 {
		t.Fatalf("defaults %#v", settings)
	}
	zero := 0
	cfgZero := Config{}
	cfgZero.Watch.MaxRetries = &zero
	if got, err := ResolveWatch(cfgZero); err != nil || got.MaxRetries != 0 || !got.MaxRetriesSet {
		t.Fatalf("explicit zero max_retries = %#v err=%v", got, err)
	}
	five := 5
	cfgFive := Config{}
	cfgFive.Watch.MaxRetries = &five
	if got, err := ResolveWatch(cfgFive); err != nil || got.MaxRetries != 5 || !got.MaxRetriesSet {
		t.Fatalf("explicit five max_retries = %#v err=%v", got, err)
	}
	neg := -1
	badRetries := Config{}
	badRetries.Watch.MaxRetries = &neg
	if _, err := ResolveWatch(badRetries); err == nil {
		t.Fatal("negative max_retries accepted")
	}
	if len(settings.Authors) != 3 || settings.Authors[0] != "OWNER" {
		t.Fatalf("authors %#v", settings.Authors)
	}
	bad := Config{}
	bad.Watch.Who = "everyone"
	if _, err := ResolveWatch(bad); err == nil {
		t.Fatal("invalid who accepted")
	}
	bad = Config{}
	bad.Watch.Interval = "never"
	if _, err := ResolveWatch(bad); err == nil {
		t.Fatal("invalid interval accepted")
	}
}
