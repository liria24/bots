package guildprofile

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/omit"
	"github.com/disgoorg/snowflake/v2"
)

type fakeMemberUpdater struct {
	calls []discord.CurrentMemberUpdate
	fn    func(upd discord.CurrentMemberUpdate) error
}

func (f *fakeMemberUpdater) UpdateCurrentMember(_ snowflake.ID, upd discord.CurrentMemberUpdate, _ ...rest.RequestOpt) (*discord.Member, error) {
	f.calls = append(f.calls, upd)
	if f.fn != nil {
		if err := f.fn(upd); err != nil {
			return nil, err
		}
	}
	return &discord.Member{}, nil
}

func makeTinyPNG(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestProfileCardAndModalConstraints(t *testing.T) {
	cmd := BuildCommand()
	if cmd.Name != "profile" {
		t.Fatalf("expected /profile, got %q", cmd.Name)
	}
	if !cmd.DefaultMemberPermissions.OK || cmd.DefaultMemberPermissions.Value == nil || *cmd.DefaultMemberPermissions.Value != discord.PermissionManageGuild {
		t.Fatalf("expected ManageGuild default permission, got %+v", cmd.DefaultMemberPermissions)
	}

	for _, avatar := range []string{"https://cdn.discordapp.com/embed/avatars/0.png", ""} {
		card := BuildCard("tts", "TTS Bot", avatar, "読み上げ機能を案内するサンプル Bio", 0x22C55E, "")
		raw, err := json.Marshal(card)
		if err != nil {
			t.Fatalf("marshal card: %v", err)
		}
		s := string(raw)
		if avatar == "" && strings.Contains(s, `"type":9`) {
			t.Fatalf("expected no Section when avatar empty, got %s", s)
		}
		if avatar != "" && !strings.Contains(s, `"type":9`) {
			t.Fatalf("expected Section when avatar present, got %s", s)
		}
		for _, forbidden := range []string{"ManageGuild", "CHANGE_NICKNAME", "voicevox-go", "$0", "RE2", "%v"} {
			if strings.Contains(s, forbidden) {
				t.Fatalf("card JSON contains forbidden token %q", forbidden)
			}
		}
		// Count components and overflow items.
		var root any
		_ = json.Unmarshal(raw, &root)
		total, maxOverflow := 0, 0
		var walk func(any)
		walk = func(n any) {
			switch v := n.(type) {
			case []any:
				for _, e := range v {
					walk(e)
				}
			case map[string]any:
				if tv, ok := v["type"].(float64); ok {
					total++
					if int(tv) == int(discord.ComponentTypeOverflowMenu) {
						items := 0
						if groups, ok := v["groups"].([]any); ok {
							for _, g := range groups {
								if gm, ok := g.(map[string]any); ok {
									if gc, ok := gm["components"].([]any); ok {
										items += len(gc)
									}
								}
							}
						}
						if items > maxOverflow {
							maxOverflow = items
						}
					}
				}
				for _, child := range v {
					walk(child)
				}
			}
		}
		walk(root)
		if total > 40 || maxOverflow > 8 {
			t.Fatalf("card exceeds limits: total=%d maxOverflow=%d", total, maxOverflow)
		}
	}

	modal := BuildEditModal("vrcitems")
	if utf8.RuneCountInString(modal.Title) > 45 {
		t.Fatalf("modal title exceeds 45 runes: %q", modal.Title)
	}
	if len(modal.Components) != 4 {
		t.Fatalf("expected 4 modal labels, got %d", len(modal.Components))
	}
	for _, c := range modal.Components {
		lbl, ok := c.(discord.LabelComponent)
		if !ok {
			t.Fatalf("expected LabelComponent, got %T", c)
		}
		if utf8.RuneCountInString(lbl.Label) > 45 || utf8.RuneCountInString(lbl.Description) > 100 {
			t.Fatalf("label/desc too long: %q / %q", lbl.Label, lbl.Description)
		}
	}
}

func TestResetMarshalsNullAvatarAndBanner(t *testing.T) {
	empty := ""
	upd := discord.CurrentMemberUpdate{
		Nick:   &empty,
		Bio:    &empty,
		Avatar: omit.New[*discord.Icon](nil),
		Banner: omit.New[*discord.Icon](nil),
	}
	raw, err := json.Marshal(upd)
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	if !strings.Contains(s, `"avatar":null`) || !strings.Contains(s, `"banner":null`) {
		t.Fatalf("expected explicit null avatar & banner, got %s", s)
	}
}

func TestFetchAttachmentIconSecurityAndMagicBytes(t *testing.T) {
	ctx := context.Background()
	tinyPNG := makeTinyPNG(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok.png":
			_, _ = w.Write(tinyPNG)
		case "/fake.png":
			_, _ = w.Write([]byte("<html>not an image</html>"))
		case "/big.png":
			w.Header().Set("Content-Length", "9000000")
			_, _ = w.Write(tinyPNG)
		case "/redirect-evil":
			http.Redirect(w, r, "https://evil.example/a.png", http.StatusFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	u, _ := url.Parse(srv.URL)
	allowed := map[string]bool{strings.ToLower(u.Hostname()): true}

	// SSRF rejected by default host allowlist and https requirement.
	if _, err := FetchAttachmentIcon(ctx, srv.Client(), discord.Attachment{URL: srv.URL + "/ok.png"}); err == nil {
		t.Fatal("expected non-Discord host rejected")
	}
	if _, err := FetchAttachmentIcon(ctx, srv.Client(), discord.Attachment{URL: "http://cdn.discordapp.com/a.png"}); err == nil {
		t.Fatal("expected http scheme rejected")
	}
	// Redirect to non-allowed host rejected.
	if _, err := fetchAttachmentIconWithHosts(ctx, srv.Client(), discord.Attachment{URL: srv.URL + "/redirect-evil"}, allowed, false); err == nil {
		t.Fatal("expected redirect to evil host rejected")
	}
	// Spoofed HTML disguised as .png rejected.
	if _, err := fetchAttachmentIconWithHosts(ctx, srv.Client(), discord.Attachment{URL: srv.URL + "/fake.png"}, allowed, false); err == nil {
		t.Fatal("expected spoofed HTML rejected")
	}
	// Oversized rejected.
	if _, err := fetchAttachmentIconWithHosts(ctx, srv.Client(), discord.Attachment{URL: srv.URL + "/big.png"}, allowed, false); err == nil {
		t.Fatal("expected oversized attachment rejected")
	}
	// Valid PNG succeeds.
	icon, err := fetchAttachmentIconWithHosts(ctx, srv.Client(), discord.Attachment{URL: srv.URL + "/ok.png"}, allowed, false)
	if err != nil || icon == nil || icon.Type != discord.IconTypePNG {
		t.Fatalf("expected valid PNG icon, got icon=%+v err=%v", icon, err)
	}
}

func TestApplyUpdateAndResetForbiddenFallback(t *testing.T) {
	ctx := context.Background()
	forbiddenErr := &rest.Error{
		Response: &http.Response{StatusCode: http.StatusForbidden},
		Code:     rest.JSONErrorCodeMissingAccess,
		Message:  "Missing Permissions",
	}

	nick := "読み上げくん"
	bio := "新しい紹介文"

	// 1. Nick + Bio with 403 -> retries Bio only and returns partial success notice without raw permission name.
	up := &fakeMemberUpdater{
		fn: func(upd discord.CurrentMemberUpdate) error {
			if upd.Nick != nil {
				return forbiddenErr
			}
			return nil
		},
	}
	msg, err := ApplyUpdate(ctx, up, 100, UpdateInput{Nick: &nick, Bio: &bio})
	if err != nil {
		t.Fatalf("expected graceful fallback, got err=%v", err)
	}
	if len(up.calls) != 2 || up.calls[1].Nick != nil || up.calls[1].Bio == nil {
		t.Fatalf("expected retry without nick, got %+v", up.calls)
	}
	if !strings.Contains(msg, "ニックネームの変更") || strings.Contains(msg, "CHANGE_NICKNAME") {
		t.Fatalf("unexpected fallback message: %q", msg)
	}

	// 2. Nick-only with 403 -> no retry, returns polite notice.
	upNickOnly := &fakeMemberUpdater{fn: func(discord.CurrentMemberUpdate) error { return forbiddenErr }}
	msg, err = ApplyUpdate(ctx, upNickOnly, 100, UpdateInput{Nick: &nick})
	if err != nil || len(upNickOnly.calls) != 1 || !strings.Contains(msg, "ニックネームの変更") {
		t.Fatalf("unexpected nick-only result: msg=%q calls=%d err=%v", msg, len(upNickOnly.calls), err)
	}

	// 3. Reset with 403 -> retries without nick and clears avatar/banner/bio.
	upReset := &fakeMemberUpdater{
		fn: func(upd discord.CurrentMemberUpdate) error {
			if upd.Nick != nil {
				return forbiddenErr
			}
			return nil
		},
	}
	msg, err = ApplyReset(ctx, upReset, 100)
	if err != nil || len(upReset.calls) != 2 || upReset.calls[1].Nick != nil || !upReset.calls[1].Avatar.OK {
		t.Fatalf("unexpected reset fallback: msg=%q calls=%+v err=%v", msg, upReset.calls, err)
	}
}
