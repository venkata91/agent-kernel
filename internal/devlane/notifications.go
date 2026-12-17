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
	URLs         []string
	Overflow     bool
}

type NotificationReader interface {
	Notifications(ctx context.Context, dir, host, since string) (PRNotifications, error)
}

func (g GH) Notifications(ctx context.Context, dir, host, since string) (PRNotifications, error) {
	args := []string{"api", "--hostname", host, "--include", "--method", "GET"}
	if since != "" {
		args = append(args, "-H", "If-Modified-Since: "+since)
	}
	args = append(args, "notifications?all=true&per_page=100")
	out, err := g.run(ctx, dir, args...)
	if err != nil {
		return PRNotifications{}, err
	}
	return parseNotifications(out, host, since)
}

func parseNotifications(out, host, since string) (PRNotifications, error) {
	head, body, ok := strings.Cut(strings.ReplaceAll(out, "\r\n", "\n"), "\n\n")
	if !ok {
		head = strings.TrimSpace(out)
	}
	lines := strings.Split(head, "\n")
	status := strings.Fields(lines[0])
	if len(status) < 2 || status[1] != "200" && status[1] != "304" {
		return PRNotifications{}, fmt.Errorf("notifications returned an unexpected HTTP status")
	}
	n := PRNotifications{LastModified: since}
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
		Subject struct {
			Type string `json:"type"`
			URL  string `json:"url"`
		} `json:"subject"`
	}
	if err := json.Unmarshal([]byte(body), &rows); err != nil {
		return PRNotifications{}, err
	}
	n.Overflow = len(rows) >= 100
	for _, row := range rows {
		if row.Subject.Type != "PullRequest" {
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
	return n, nil
}
