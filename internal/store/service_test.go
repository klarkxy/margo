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
	if settings.Interval != 2*time.Minute || settings.Who != "mine" || settings.Debounce != 5*time.Minute || settings.MaxJobs != 2 || settings.JobTimeout != 45*time.Minute || settings.PerHour != 3 || settings.PerDay != 20 || settings.KeepDays != 14 {
		t.Fatalf("defaults %#v", settings)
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
