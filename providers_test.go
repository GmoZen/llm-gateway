package main

import "testing"

func TestParseProviders(t *testing.T) {
	providers, err := parseProviders("primary=https://api.anthropic.com, backup=http://localhost:9000")
	if err != nil {
		t.Fatal(err)
	}
	if len(providers) != 2 || providers[0].name != "primary" || providers[1].url.Host != "localhost:9000" {
		t.Errorf("got %+v", providers)
	}

	for _, bad := range []string{
		"",                                // nothing configured
		"https://api.anthropic.com",       // missing name=
		"x=not a url",                     // no scheme/host
		"x=https://example.com/some/path", // paths aren't supported
	} {
		if _, err := parseProviders(bad); err == nil {
			t.Errorf("parseProviders(%q): want an error", bad)
		}
	}
}
