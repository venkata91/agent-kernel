package devlane

import (
	"context"
	"encoding/json"
	"fmt"
	"net/textproto"
	"net/url"
	"strings"
)

type PRNotifications struct {
	LastModified string
	Since        string
	URLs         []string
	Overflow     bool
}

type NotificationReader interface {
	Notifications(ctx context.Context, dir, host, lastModified, since string) (PRNotifications, error)
}

func (g GH) Notifications(ctx context.Context, dir, host, lastModified, since string) (PRNotifications, error) {
	args := []string{"api", "--hostname", host, "--include", "--method", "GET"}
	if lastModified != "" {
		args = append(args, "-H", "If-Modified-Since: "+lastModified)
	}
	path := "notifications?all=true&per_page=100"
	if since != "" {
		path += "&since=" + url.QueryEscape(since)
	}
	args = append(args, path)
	// gh exits nonzero for HTTP 304, but its headers prove the feed is unchanged.
	out, err := g.runOutput(ctx, dir, args...)
	status := strings.Fields(strings.SplitN(out, "\n", 2)[0])
	if err != nil && (len(status) < 2 || !strings.HasPrefix(status[0], "HTTP/") || status[1] != "304") {
		return PRNotifications{}, err
	}
	return parseNotifications(out, host, lastModified, since)
}

func parseNotifications(out, host, lastModified, since string) (PRNotifications, error) {
	head, body, ok := strings.Cut(strings.ReplaceAll(out, "\r\n", "\n"), "\n\n")
	if !ok {
		head = strings.TrimSpace(out)
	}
	lines := strings.Split(head, "\n")
	status := strings.Fields(lines[0])
	if len(status) < 2 || status[1] != "200" && status[1] != "304" {
		return PRNotifications{}, fmt.Errorf("notifications returned an unexpected HTTP status")
	}
	n := PRNotifications{LastModified: lastModified, Since: since}
	for _, line := range lines[1:] {
		k, v, _ := strings.Cut(line, ":")
		if textproto.CanonicalMIMEHeaderKey(k) == "Last-Modified" {
			n.LastModified = strings.TrimSpace(v)
		}
	}
	if status[1] == "304" {
		return n, nil
	}
	var rows []struct {
		UpdatedAt string `json:"updated_at"`
		Subject   struct {
			Type string `json:"type"`
			URL  string `json:"url"`
		} `json:"subject"`
	}
	if err := json.Unmarshal([]byte(body), &rows); err != nil {
		return PRNotifications{}, err
	}
	oldest := ""
	for _, row := range rows {
		if row.UpdatedAt == "" {
			return PRNotifications{}, fmt.Errorf("notifications returned a row without updated_at")
		}
		if oldest == "" || row.UpdatedAt < oldest {
			oldest = row.UpdatedAt
		}
		if row.UpdatedAt > n.Since {
			n.Since = row.UpdatedAt
		}
		// Conditional reads can ignore since, so filter the returned page too.
		if row.UpdatedAt < since || row.Subject.Type != "PullRequest" {
			continue
		}
		u, err := url.Parse(row.Subject.URL)
		if err != nil {
			return PRNotifications{}, err
		}
		_, path, ok := strings.Cut(u.Path, "/repos/")
		parts := strings.Split(path, "/")
		if !ok || len(parts) != 4 || parts[2] != "pulls" {
			return PRNotifications{}, fmt.Errorf("notifications returned an invalid PR subject")
		}
		pr := "https://" + host + "/" + parts[0] + "/" + parts[1] + "/pull/" + parts[3]
		if _, _, _, err := ParsePRURL(pr); err != nil {
			return PRNotifications{}, err
		}
		n.URLs = append(n.URLs, pr)
	}
	n.Overflow = len(rows) >= 100 && oldest >= since
	return n, nil
}
