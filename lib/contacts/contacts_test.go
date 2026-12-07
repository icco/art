package contacts

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"google.golang.org/api/option"
	"google.golang.org/api/people/v1"
)

func testClient(t *testing.T, srv *httptest.Server) *Client {
	t.Helper()
	svc, err := people.NewService(context.Background(),
		option.WithEndpoint(srv.URL+"/"),
		option.WithHTTPClient(srv.Client()))
	if err != nil {
		t.Fatalf("new service: %v", err)
	}
	return &Client{svc: svc}
}

func person(emails ...string) *people.Person {
	p := &people.Person{}
	for _, e := range emails {
		p.EmailAddresses = append(p.EmailAddresses, &people.EmailAddress{Value: e})
	}
	return p
}

func TestAddEmailsFollowsPages(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/people/me/connections" {
			http.Error(w, "unexpected "+r.URL.Path, http.StatusNotFound)
			return
		}
		if got := r.URL.Query().Get("personFields"); got != "emailAddresses" {
			t.Errorf("personFields = %q, want emailAddresses", got)
		}
		resp := &people.ListConnectionsResponse{
			Connections:   []*people.Person{person("Ada@Example.com", "ada@work.example"), person()},
			NextPageToken: "p2",
		}
		if r.URL.Query().Get("pageToken") == "p2" {
			resp = &people.ListConnectionsResponse{Connections: []*people.Person{person("bob@example.com")}}
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(resp); err != nil {
			t.Errorf("encode: %v", err)
		}
	}))
	defer srv.Close()

	set := Set{}
	if err := testClient(t, srv).AddEmails(context.Background(), set); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"ada@example.com", "ada@work.example", "bob@example.com"} {
		if _, ok := set[want]; !ok {
			t.Errorf("set missing %q: %v", want, set)
		}
	}
	if len(set) != 3 {
		t.Errorf("len = %d, want 3: %v", len(set), set)
	}
}

func TestAddEmailsSurfacesError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error": {"code": 403, "message": "insufficient scope"}}`, http.StatusForbidden)
	}))
	defer srv.Close()

	if err := testClient(t, srv).AddEmails(context.Background(), Set{}); err == nil {
		t.Fatal("expected an error when the People API refuses the request")
	}
}

func TestSetHasSender(t *testing.T) {
	set := Set{}
	set.Add(" Ada@Example.com ")
	set.Add("")

	tests := []struct {
		from string
		want bool
	}{
		{"ada@example.com", true},
		{"Ada Lovelace <ADA@example.com>", true},
		{`"Lovelace, Ada" <ada@example.com>`, true},
		{"Bob <bob@example.com>, Ada <ada@example.com>", true},
		{"bob@example.com", false},
		{"Ada Lovelace <ada@example.com.evil.test>", false},
		{"ada@example.com <bob@example.com>", false},
		{"not an address", false},
		{"", false},
	}
	for _, tt := range tests {
		if got := set.HasSender(tt.from); got != tt.want {
			t.Errorf("HasSender(%q) = %v, want %v", tt.from, got, tt.want)
		}
	}
	if len(set) != 1 {
		t.Errorf("blank address was stored: %v", set)
	}
	if (Set{}).HasSender("ada@example.com") || Set(nil).HasSender("ada@example.com") {
		t.Error("an empty set must match nothing")
	}
}
