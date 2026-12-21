package guildprofile

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/omit"
	"github.com/disgoorg/snowflake/v2"
)

const (
	MaxNickRunes         = 32
	MaxBioRunes          = 190
	maxProfileImageBytes = 8 * 1024 * 1024
	maxRedirectHops      = 3

	errMsgNickPermission = "ニックネームの変更にはボットへの「ニックネームの変更」権限が必要です。"
)

var defaultAllowedImageHosts = map[string]bool{
	"cdn.discordapp.com":   true,
	"media.discordapp.net": true,
}

// MemberUpdater abstracts the Discord REST call used to update the bot's per-guild profile.
type MemberUpdater interface {
	UpdateCurrentMember(guildID snowflake.ID, memberUpdate discord.CurrentMemberUpdate, opts ...rest.RequestOpt) (*discord.Member, error)
}

// UpdateInput holds optional fields for a per-guild profile update.
type UpdateInput struct {
	Nick   *string
	Bio    *string
	Avatar *discord.Icon
	Banner *discord.Icon
}

// CustomIDEdit returns the button custom ID that opens the profile edit modal.
func CustomIDEdit(prefix string) string { return prefix + ":profile:edit" }

// CustomIDAutoBio returns the button custom ID that writes the auto-generated bio.
func CustomIDAutoBio(prefix string) string { return prefix + ":profile:auto_bio" }

// CustomIDReset returns the overflow menu custom ID that resets guild overrides.
func CustomIDReset(prefix string) string { return prefix + ":profile:reset" }

// CustomIDModal returns the modal custom ID for submitting profile edits.
func CustomIDModal(prefix string) string { return prefix + ":modal:profile_edit" }

// BuildCommand returns the top-level /profile slash command definition.
func BuildCommand() discord.SlashCommandCreate {
	return discord.SlashCommandCreate{
		Name:                     "profile",
		Description:              "このサーバーでの Bot プロフィール（名前・アイコン・バナー・自己紹介）を設定",
		DefaultMemberPermissions: omit.NewPtr(discord.PermissionManageGuild),
	}
}

// BuildCard renders the Components V2 management card for per-guild Bot profile customization.
func BuildCard(prefix, botDisplayName, avatarURL, autoBioPreview string, accentColor int, notice string) []discord.LayoutComponent {
	if accentColor <= 0 {
		accentColor = 0x5865F2
	}
	var desc strings.Builder
	if notice != "" {
		desc.WriteString(notice)
		desc.WriteString("\n\n")
	}
	fmt.Fprintf(&desc,
		"**%s** のこのサーバー専用の表示（ニックネーム・アバター・バナー・自己紹介）を変更できます。\n他のサーバーの表示には影響しません。",
		botDisplayName,
	)

	titleBlock := discord.NewTextDisplay("### 🪪 サーバー別 Bot プロフィール")
	bodyBlock := discord.NewTextDisplay(desc.String())

	items := make([]discord.ContainerSubComponent, 0, 6)
	if avatarURL != "" {
		items = append(items, discord.NewSection(titleBlock, bodyBlock).WithAccessory(
			discord.NewThumbnail(avatarURL).WithSize(discord.ThumbnailSizeSmall),
		))
	} else {
		items = append(items, titleBlock, bodyBlock)
	}

	preview := ClampBio(strings.TrimSpace(autoBioPreview))
	if preview == "" {
		preview = "このサーバー向けの機能案内テキストを設定できます。"
	}
	items = append(items,
		discord.NewCollapsible(
			discord.NewCollapsibleItem(
				"自動生成される自己紹介プレビュー",
				discord.NewTextDisplay(preview),
			),
		),
		discord.NewSmallSeparator(),
		discord.NewActionRow(
			discord.NewPrimaryButton("プロフィールを編集", CustomIDEdit(prefix)).WithEmoji(discord.NewComponentEmoji("✏️")),
			discord.NewSecondaryButton("機能案内 Bio を反映", CustomIDAutoBio(prefix)).WithEmoji(discord.NewComponentEmoji("📝")),
			discord.NewOverflowMenu(
				discord.NewOverflowMenuGroup(
					discord.NewDangerMenuActionItem("サーバー別設定をリセット", CustomIDReset(prefix)).
						WithEmoji(discord.NewComponentEmoji("🔄")).
						WithDescription("名前・アイコン・バナー・自己紹介を既定に戻す"),
				).WithLabel("リセット"),
			),
		),
	)

	return []discord.LayoutComponent{
		discord.NewContainer(items...).WithAccentColor(accentColor),
	}
}

// BuildEditModal builds the Modal V2 form for editing per-guild Bot profile fields.
func BuildEditModal(prefix string) discord.ModalCreate {
	return discord.NewModalCreate(
		CustomIDModal(prefix),
		"サーバー別プロフィール編集",
		discord.NewLabel(
			"ニックネーム",
			discord.NewShortTextInput("nick").WithRequired(false).WithMaxLength(MaxNickRunes).WithPlaceholder("空欄で変更しない"),
		).WithDescription("このサーバーでの表示名（最大 32 文字・空欄で維持）"),
		discord.NewLabel(
			"自己紹介（Bio）",
			discord.NewParagraphTextInput("bio").WithRequired(false).WithMaxLength(MaxBioRunes).WithPlaceholder("空欄で変更しない"),
		).WithDescription("プロフィールに表示する紹介文（最大 190 文字・空欄で維持）"),
		discord.NewLabel(
			"アバター画像",
			discord.NewFileUpload("avatar").WithRequired(false).WithMinValues(0).WithMaxValues(1).WithFileTypes(discord.FileTypeGroupImage),
		).WithDescription("PNG / JPEG / GIF / WebP（8MB 以下・未選択で維持）"),
		discord.NewLabel(
			"バナー画像",
			discord.NewFileUpload("banner").WithRequired(false).WithMinValues(0).WithMaxValues(1).WithFileTypes(discord.FileTypeGroupImage),
		).WithDescription("PNG / JPEG / GIF / WebP（8MB 以下・未選択で維持）"),
	)
}

// ClampBio trims s to at most MaxBioRunes runes.
func ClampBio(s string) string {
	if utf8.RuneCountInString(s) <= MaxBioRunes {
		return s
	}
	var b strings.Builder
	count := 0
	for _, r := range s {
		if count >= MaxBioRunes {
			break
		}
		b.WriteRune(r)
		count++
	}
	return b.String()
}

// FetchAttachmentIcon downloads a Discord CDN image attachment safely (SSRF-guarded, <= 8 MiB,
// magic-byte validated) and encodes it as a Discord Data URI Icon.
func FetchAttachmentIcon(ctx context.Context, httpClient *http.Client, att discord.Attachment) (*discord.Icon, error) {
	return fetchAttachmentIconWithHosts(ctx, httpClient, att, defaultAllowedImageHosts, true)
}

func fetchAttachmentIconWithHosts(
	ctx context.Context,
	httpClient *http.Client,
	att discord.Attachment,
	allowedHosts map[string]bool,
	requireHTTPS bool,
) (*discord.Icon, error) {
	if att.Size > maxProfileImageBytes {
		return nil, errors.New("画像サイズは 8MB 以下にしてください。")
	}
	rawURL := strings.TrimSpace(att.URL)
	if rawURL == "" {
		return nil, errors.New("添付ファイルの URL を取得できませんでした。")
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return nil, errors.New("添付ファイルの URL が不正です。")
	}
	if err := validateImageURL(parsed, allowedHosts, requireHTTPS); err != nil {
		return nil, err
	}

	baseClient := httpClient
	if baseClient == nil {
		baseClient = &http.Client{Timeout: 10 * time.Second}
	}
	client := *baseClient
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= maxRedirectHops {
			return errors.New("画像ダウンロードのリダイレクト回数が上限を超えました。")
		}
		return validateImageURL(req.URL, allowedHosts, requireHTTPS)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, parsed.String(), nil)
	if err != nil {
		return nil, errors.New("画像の取得リクエスト作成に失敗しました。")
	}
	resp, err := client.Do(req)
	if err != nil {
		slog.Warn("guildprofile attachment fetch failed", slog.Any("err", err))
		return nil, errors.New("画像のダウンロードに失敗しました。時間をおいて再度お試しください。")
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode != http.StatusOK {
		slog.Warn("guildprofile attachment returned non-200", slog.Int("status", resp.StatusCode))
		return nil, errors.New("画像の取得に失敗しました。別の画像をお試しください。")
	}
	if resp.ContentLength > maxProfileImageBytes {
		return nil, errors.New("画像サイズは 8MB 以下にしてください。")
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxProfileImageBytes+1))
	if err != nil {
		slog.Warn("guildprofile attachment read failed", slog.Any("err", err))
		return nil, errors.New("画像の読み込みに失敗しました。")
	}
	if len(data) == 0 {
		return nil, errors.New("画像ファイルが空です。")
	}
	if len(data) > maxProfileImageBytes {
		return nil, errors.New("画像サイズは 8MB 以下にしてください。")
	}

	iconType, ok := detectDiscordIconType(data)
	if !ok {
		return nil, errors.New("PNG / JPEG / GIF / WebP 形式の画像ファイルを指定してください。")
	}
	icon, err := discord.NewIcon(iconType, bytes.NewReader(data))
	if err != nil {
		slog.Warn("guildprofile icon encoding failed", slog.Any("err", err))
		return nil, errors.New("画像データの変換に失敗しました。")
	}
	return icon, nil
}

func validateImageURL(u *url.URL, allowedHosts map[string]bool, requireHTTPS bool) error {
	if u == nil || u.Host == "" {
		return errors.New("許可されていない画像 URL です。")
	}
	if requireHTTPS && !strings.EqualFold(u.Scheme, "https") {
		return errors.New("許可されていない画像 URL です。")
	}
	if !requireHTTPS && !strings.EqualFold(u.Scheme, "https") && !strings.EqualFold(u.Scheme, "http") {
		return errors.New("許可されていない画像 URL です。")
	}
	host := strings.ToLower(u.Hostname())
	if !allowedHosts[host] {
		return errors.New("許可されていない画像配信元です。")
	}
	return nil
}

func detectDiscordIconType(data []byte) (discord.IconType, bool) {
	switch {
	case len(data) >= 8 && bytes.Equal(data[:8], []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}):
		return discord.IconTypePNG, true
	case len(data) >= 3 && data[0] == 0xFF && data[1] == 0xD8 && data[2] == 0xFF:
		return discord.IconTypeJPEG, true
	case len(data) >= 6 && (string(data[:6]) == "GIF87a" || string(data[:6]) == "GIF89a"):
		return discord.IconTypeGIF, true
	case len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP":
		return discord.IconTypeWEBP, true
	default:
		return "", false
	}
}

// ParseUpdateFromModal extracts UpdateInput from a submitted profile edit modal,
// downloading any uploaded avatar/banner image attachments safely.
func ParseUpdateFromModal(ctx context.Context, data discord.ModalSubmitInteractionData, httpClient *http.Client) (UpdateInput, error) {
	var in UpdateInput
	if nick, ok := data.OptText("nick"); ok {
		trimmed := strings.TrimSpace(nick)
		if trimmed != "" {
			if utf8.RuneCountInString(trimmed) > MaxNickRunes {
				return UpdateInput{}, errors.New("ニックネームは 32 文字以内で入力してください。")
			}
			in.Nick = &trimmed
		}
	}
	if bio, ok := data.OptText("bio"); ok {
		trimmed := strings.TrimSpace(bio)
		if trimmed != "" {
			if utf8.RuneCountInString(trimmed) > MaxBioRunes {
				return UpdateInput{}, errors.New("自己紹介は 190 文字以内で入力してください。")
			}
			in.Bio = &trimmed
		}
	}
	if atts, ok := data.OptAttachments("avatar"); ok && len(atts) > 0 {
		icon, err := FetchAttachmentIcon(ctx, httpClient, atts[0])
		if err != nil {
			return UpdateInput{}, fmt.Errorf("アバター画像: %w", err)
		}
		in.Avatar = icon
	}
	if atts, ok := data.OptAttachments("banner"); ok && len(atts) > 0 {
		icon, err := FetchAttachmentIcon(ctx, httpClient, atts[0])
		if err != nil {
			return UpdateInput{}, fmt.Errorf("バナー画像: %w", err)
		}
		in.Banner = icon
	}
	return in, nil
}

// ApplyUpdate applies non-nil fields in in to the bot's per-guild member profile.
// If Discord rejects the nickname update due to missing permission (403), it gracefully
// retries the remaining fields and reports a clear Japanese note.
func ApplyUpdate(ctx context.Context, updater MemberUpdater, guildID snowflake.ID, in UpdateInput) (string, error) {
	if updater == nil {
		return "", errors.New("プロフィール更新の準備ができていません。時間をおいて再度お試しください。")
	}
	if in.Nick == nil && in.Bio == nil && in.Avatar == nil && in.Banner == nil {
		return "変更する項目が入力または選択されていません。", nil
	}

	upd := discord.CurrentMemberUpdate{}
	var updatedParts []string
	if in.Nick != nil {
		nick := strings.TrimSpace(*in.Nick)
		if utf8.RuneCountInString(nick) > MaxNickRunes {
			return "", errors.New("ニックネームは 32 文字以内で入力してください。")
		}
		upd.Nick = &nick
		updatedParts = append(updatedParts, "ニックネーム")
	}
	if in.Bio != nil {
		bio := strings.TrimSpace(*in.Bio)
		if utf8.RuneCountInString(bio) > MaxBioRunes {
			return "", errors.New("自己紹介は 190 文字以内で入力してください。")
		}
		upd.Bio = &bio
		updatedParts = append(updatedParts, "自己紹介")
	}
	if in.Avatar != nil {
		upd.Avatar = omit.New(in.Avatar)
		updatedParts = append(updatedParts, "アバター")
	}
	if in.Banner != nil {
		upd.Banner = omit.New(in.Banner)
		updatedParts = append(updatedParts, "バナー")
	}

	_, err := updater.UpdateCurrentMember(guildID, upd, rest.WithCtx(ctx))
	if err == nil {
		return fmt.Sprintf("✅ このサーバーのプロフィールを更新しました（%s）。", strings.Join(updatedParts, "・")), nil
	}
	if upd.Nick != nil && isForbiddenError(err) {
		hasOthers := upd.Bio != nil || upd.Avatar.OK || upd.Banner.OK
		if !hasOthers {
			return "⚠️ " + errMsgNickPermission, nil
		}
		upd.Nick = nil
		remaining := updatedParts[1:]
		if _, retryErr := updater.UpdateCurrentMember(guildID, upd, rest.WithCtx(ctx)); retryErr != nil {
			slog.Warn("guildprofile retry without nick failed", slog.String("guild_id", guildID.String()), slog.Any("err", retryErr))
			return "", errors.New("プロフィールの更新に失敗しました。時間をおいて再度お試しください。")
		}
		return fmt.Sprintf("⚠️ %sを更新しましたが、%s", strings.Join(remaining, "・"), errMsgNickPermission), nil
	}

	slog.Warn("guildprofile update failed", slog.String("guild_id", guildID.String()), slog.Any("err", err))
	return "", errors.New("プロフィールの更新に失敗しました。時間をおいて再度お試しください。")
}

// ApplyReset clears per-guild nickname, bio, avatar, and banner back to global defaults.
func ApplyReset(ctx context.Context, updater MemberUpdater, guildID snowflake.ID) (string, error) {
	if updater == nil {
		return "", errors.New("プロフィール更新の準備ができていません。時間をおいて再度お試しください。")
	}
	empty := ""
	upd := discord.CurrentMemberUpdate{
		Nick:   &empty,
		Bio:    &empty,
		Avatar: omit.New[*discord.Icon](nil),
		Banner: omit.New[*discord.Icon](nil),
	}
	_, err := updater.UpdateCurrentMember(guildID, upd, rest.WithCtx(ctx))
	if err == nil {
		return "🔄 このサーバー別のプロフィール設定をリセットしました。", nil
	}
	if isForbiddenError(err) {
		upd.Nick = nil
		if _, retryErr := updater.UpdateCurrentMember(guildID, upd, rest.WithCtx(ctx)); retryErr != nil {
			slog.Warn("guildprofile reset retry without nick failed", slog.String("guild_id", guildID.String()), slog.Any("err", retryErr))
			return "", errors.New("プロフィールのリセットに失敗しました。時間をおいて再度お試しください。")
		}
		return "⚠️ アイコン・バナー・自己紹介をリセットしました。ニックネームのリセットにはボットへの「ニックネームの変更」権限が必要です。", nil
	}
	slog.Warn("guildprofile reset failed", slog.String("guild_id", guildID.String()), slog.Any("err", err))
	return "", errors.New("プロフィールのリセットに失敗しました。時間をおいて再度お試しください。")
}

func isForbiddenError(err error) bool {
	var rErr *rest.Error
	if !errors.As(err, &rErr) {
		return false
	}
	if rErr.Response != nil && rErr.Response.StatusCode == http.StatusForbidden {
		return true
	}
	return rErr.Code == rest.JSONErrorCodeLackPermissionsToPerformAction || rErr.Code == rest.JSONErrorCodeMissingAccess
}
