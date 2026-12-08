package update

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"foxtrack-bridge/version"
)

// fakeGitHub serves /releases/latest like GitHub does (newest non-draft,
// non-prerelease) and /releases (everything, newest first).
func fakeGitHub(t *testing.T, releases []releaseResponse) {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/"+repoOwner+"/"+repoName+"/releases/latest", func(w http.ResponseWriter, r *http.Request) {
		for _, rel := range releases {
			if !rel.Draft && !rel.Prerelease {
				json.NewEncoder(w).Encode(rel)
				return
			}
		}
		http.NotFound(w, r)
	})
	mux.HandleFunc("/repos/"+repoOwner+"/"+repoName+"/releases", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(releases)
	})
	srv := httptest.NewServer(mux)
	oldBase, oldVer := apiBase, version.AppVersion
	apiBase = srv.URL
	resetCache()
	t.Cleanup(func() {
		srv.Close()
		apiBase = oldBase
		version.AppVersion = oldVer
		SetChannelSource(nil)
		resetCache()
	})
}

func resetCache() {
	cacheMu.Lock()
	cachedAt = time.Time{}
	cachedChan = ""
	cacheMu.Unlock()
}

func setChannel(c string) { SetChannelSource(func() string { return c }) }

var testReleases = []releaseResponse{
	{TagName: "v2.7.0-rc.1", Prerelease: true},
	{TagName: "v2.7.0-beta.2", Prerelease: true},
	{TagName: "v2.7.1", Draft: true},
	{TagName: "v2.6.6"},
	{TagName: "v2.6.5"},
}

func TestStableChannelNeverOffersPrerelease(t *testing.T) {
	for _, channel := range []string{"", "stable", "garbage"} {
		fakeGitHub(t, testReleases)
		version.AppVersion = "2.6.5"
		setChannel(channel)
		res, err := CheckLatest(context.Background())
		if err != nil {
			t.Fatalf("channel %q: %v", channel, err)
		}
		if res.LatestVersion != "v2.6.6" || !res.Available {
			t.Fatalf("channel %q: got latest=%s available=%v, want v2.6.6 true", channel, res.LatestVersion, res.Available)
		}
	}
}

func TestMissingChannelSourceIsStable(t *testing.T) {
	fakeGitHub(t, testReleases)
	SetChannelSource(nil)
	version.AppVersion = "2.6.6"
	res, err := CheckLatest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Available || res.LatestVersion != "v2.6.6" {
		t.Fatalf("got %+v", res)
	}
}

func TestStableIgnoresPrereleaseTagEvenIfServedAsLatest(t *testing.T) {
	// Defence in depth: a tag with "-" is refused even if the API says it is
	// the latest and does not flag it as a prerelease.
	fakeGitHub(t, []releaseResponse{{TagName: "v2.7.0-beta.1"}})
	version.AppVersion = "2.6.6"
	setChannel("")
	if _, err := CheckLatest(context.Background()); err == nil {
		t.Fatal("stable channel accepted a -beta tag")
	}
}

func TestBetaChannelOffersHighestPrerelease(t *testing.T) {
	fakeGitHub(t, testReleases)
	version.AppVersion = "2.6.6"
	setChannel("beta")
	res, err := CheckLatest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.LatestVersion != "v2.7.0-rc.1" || !res.Available {
		t.Fatalf("got latest=%s available=%v, want v2.7.0-rc.1 true (draft v2.7.1 must be skipped)", res.LatestVersion, res.Available)
	}
}

func TestBetaPrefersFinalOverItsOwnPrerelease(t *testing.T) {
	fakeGitHub(t, []releaseResponse{{TagName: "v2.7.0-rc.1", Prerelease: true}, {TagName: "v2.7.0"}})
	version.AppVersion = "2.7.0-beta.1"
	setChannel("beta")
	res, err := CheckLatest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.LatestVersion != "v2.7.0" || !res.Available {
		t.Fatalf("got %+v", res)
	}
}

func TestChannelSwitchBypassesCache(t *testing.T) {
	fakeGitHub(t, testReleases)
	version.AppVersion = "2.6.6"
	setChannel("")
	if res, _ := CheckLatest(context.Background()); res.Available {
		t.Fatal("stable should have nothing")
	}
	setChannel("beta")
	res, err := CheckLatest(context.Background())
	if err != nil || !res.Available {
		t.Fatalf("beta after stable served from stale cache: %+v %v", res, err)
	}
}

func TestDevVersionNeverOfferedOlderRelease(t *testing.T) {
	fakeGitHub(t, testReleases)
	version.AppVersion = "2.7.0-dev.abc1234"
	setChannel("")
	res, err := CheckLatest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.DevBuild || res.Available {
		t.Fatalf("2.7.0-dev build must be a checked build and not offered v2.6.6: %+v", res)
	}
}

func TestUserMessagesHideRawDetail(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "secret rate limit detail", http.StatusForbidden)
	}))
	defer srv.Close()
	old := apiBase
	apiBase = srv.URL
	defer func() { apiBase = old; resetCache() }()
	resetCache()
	version.AppVersion = "2.6.5"
	defer func() { version.AppVersion = "dev" }()
	_, err := CheckLatest(context.Background())
	if err == nil || err.Error() != msgCheckFailed || strings.Contains(err.Error(), "403") {
		t.Fatalf("got %v", err)
	}
}

func TestNormalizeChannel(t *testing.T) {
	for in, want := range map[string]string{"": "stable", "stable": "stable", "beta": "beta", " Beta ": "beta", "x": "stable"} {
		if got := NormalizeChannel(in); got != want {
			t.Fatalf("NormalizeChannel(%q)=%q want %q", in, got, want)
		}
	}
}
