package web

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

type repositoryTransport func(*http.Request) (*http.Response, error)

func (f repositoryTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRepositoryPageTransport(t *testing.T) {
	old := http.DefaultTransport
	defer func() { http.DefaultTransport = old }()
	for _, test := range []struct{ kind, origin, path string }{
		{"github", "https://api.github.com", "/repos/org/repo/issues?state=all&per_page=100&milestone=4&page=2"},
		{"gitlab", "https://gitlab.com", "/api/v4/projects/org%2Frepo/milestones/4/issues?per_page=100&page=2"},
		{"gitea", "https://gitea.com", "/api/v1/repos/org/repo/issues?state=all&type=issues&limit=100&page=2"},
		{"forgejo", "https://codeberg.org", "/api/v1/repos/org/repo/issues?state=all&type=issues&limit=100&page=2"},
	} {
		status, calls := 200, 0
		http.DefaultTransport = repositoryTransport(func(r *http.Request) (*http.Response, error) {
			calls++
			if r.URL.String() != test.origin+test.path || r.Header.Get("Cookie") != "" {
				t.Fatal("unexpected target or cookie")
			}
			if test.kind == "gitlab" {
				if r.Header.Get("PRIVATE-TOKEN") != "fixture" {
					t.Fatal("missing gitlab header")
				}
			} else if r.Header.Get("Authorization") != "token fixture" {
				t.Fatal("missing authorization")
			}
			return &http.Response{StatusCode: status, Header: http.Header{"Location": {"https://example.invalid/"}}, Body: io.NopCloser(strings.NewReader("[]"))}, nil
		})
		fetch := func(host string) error {
			_, err := fetchRepositoryPage(context.Background(), test.kind, host, "org/repo", "4", 2, "fixture")
			return err
		}
		if fetch(test.origin) != nil {
			t.Fatal(test.kind)
		}
		status = 302
		if fetch(test.origin) == nil || fetch("https://example.invalid") == nil || calls != 2 {
			t.Fatal("redirect or host change accepted")
		}
	}
}
