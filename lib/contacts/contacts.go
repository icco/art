// Package contacts reads an account's saved Google contacts so triage can
// protect mail from people Nat knows.
package contacts

import (
	"context"
	"net/mail"
	"strings"

	"go.icco.me/art/lib/models"
	"go.icco.me/art/lib/oauth"
	"google.golang.org/api/option"
	"google.golang.org/api/people/v1"
)

// pageSize is the People API maximum for connections.list.
const pageSize = 1000

// Client is a People API client bound to a single linked account.
type Client struct {
	svc *people.Service
}

// NewClient constructs a Client for the given account kind, using the token
// stored by the OAuth Flow.
func NewClient(ctx context.Context, flow *oauth.Flow, kind models.AccountKind) (*Client, error) {
	ts, _, err := flow.TokenSource(ctx, kind)
	if err != nil {
		return nil, err
	}
	svc, err := people.NewService(ctx, option.WithTokenSource(ts))
	if err != nil {
		return nil, err
	}
	return &Client{svc: svc}, nil
}

// AddEmails adds every email address of the account's saved contacts to set.
// Only "My Contacts" are listed, never the auto-saved "Other contacts".
func (c *Client) AddEmails(ctx context.Context, set Set) error {
	return c.svc.People.Connections.List("people/me").
		PersonFields("emailAddresses").
		PageSize(pageSize).
		Pages(ctx, func(resp *people.ListConnectionsResponse) error {
			for _, p := range resp.Connections {
				for _, e := range p.EmailAddresses {
					set.Add(e.Value)
				}
			}
			return nil
		})
}

// Set is a set of normalized contact email addresses. It is held in memory for
// one triage run and never persisted.
type Set map[string]struct{}

// Add records one email address; blanks are ignored.
func (s Set) Add(email string) {
	if e := normalize(email); e != "" {
		s[e] = struct{}{}
	}
}

// HasSender reports whether any author in a From header value is a contact. A
// header that does not parse matches nothing.
func (s Set) HasSender(from string) bool {
	if len(s) == 0 {
		return false
	}
	addrs, err := mail.ParseAddressList(from)
	if err != nil {
		return false
	}
	for _, a := range addrs {
		if _, ok := s[normalize(a.Address)]; ok {
			return true
		}
	}
	return false
}

func normalize(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}
