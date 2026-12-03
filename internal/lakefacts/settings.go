// Package lakefacts is the Lake Facts & Trivia overlay: verified facts and
// quiz questions about the lake, written with Google's Gemini API under
// Google Search grounding, fact-checked by a second grounded call, metered
// against daily and lifetime spending caps, and rotated onto a card in its
// own overlay box. The chat game (chat.go) lets viewers answer quizzes in the
// YouTube live chat. A port of lake_facts.py and chat_game.py with the same
// files, so the WebUI and an existing library carry over unchanged.
package lakefacts

import (
	"encoding/json"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Model is one Gemini model's pricing: USD per 1M tokens, search in USD per
// 1,000 billable units. SearchUnit "query" bills every Google search the
// model runs (Gemini 3); "prompt" bills each grounded request once (2.5).
type Model struct {
	ID         string
	Label      string
	In, Out    float64
	Search     float64
	SearchUnit string
	FreeSearch int    // allowance before Google charges
	FreePeriod string // month | day
}

// Models in the order the WebUI lists them. Sources:
// ai.google.dev/gemini-api/docs/pricing, December 2026.
var Models = []Model{
	{"gemini-3.1-flash-lite", "Gemini 3.1 Flash-Lite (cheapest)", 0.25, 1.50, 14.0, "query", 5000, "month"},
	{"gemini-3-flash-preview", "Gemini 3 Flash (preview)", 0.50, 3.00, 14.0, "query", 5000, "month"},
	{"gemini-3.8-flash", "Gemini 3.8 Flash (newest, recommended)", 1.50, 7.50, 14.0, "query", 5000, "month"},
	{"gemini-3.5-flash", "Gemini 3.5 Flash", 1.50, 9.00, 14.0, "query", 5000, "month"},
	{"gemini-2.5-flash-lite", "Gemini 2.5 Flash-Lite (older)", 0.10, 0.40, 35.0, "prompt", 1500, "day"},
	{"gemini-2.5-flash", "Gemini 2.5 Flash (older)", 0.30, 2.50, 35.0, "prompt", 1500, "day"},
}

// DefaultModel is used when the setting is unknown.
const DefaultModel = "gemini-3.8-flash"

func modelByID(id string) (Model, bool) {
	for _, m := range Models {
		if m.ID == id {
			return m, true
		}
	}
	return Model{}, false
}

// Categories, in order.
var CategoryOrder = []string{"history", "nature", "science", "funny", "legends", "people", "recent"}

// Categories maps a category to its label.
var Categories = map[string]string{
	"history": "History",
	"nature":  "Nature & Wildlife",
	"science": "Science & Geology",
	"funny":   "Funny But True",
	"legends": "Legends & Lore",
	"people":  "People & Places",
	"recent":  "Recent News",
}

// Limits.
const (
	MaxOutputTokens    = 16384 // thinking tokens count against this on Gemini 2.5/3
	estToolInputTokens = 12000 // worst-case guesses for the pre-call budget check
	estSearchQueries   = 6
	MaxBank            = 600
	rememberDeleted    = 300
	verifyGroup        = 5
)

// Settings is lake_facts.json (field order as Python writes it).
type Settings struct {
	Enabled           bool     `json:"enabled"`
	LakeName          string   `json:"lake_name"`
	LakeRegion        string   `json:"lake_region"`
	Title             string   `json:"title"`
	Model             string   `json:"model"`
	CustomModel       string   `json:"custom_model"`
	CustomPriceIn     float64  `json:"custom_price_in"`
	CustomPriceOut    float64  `json:"custom_price_out"`
	SearchPrice       float64  `json:"search_price"`
	FreeSearches      bool     `json:"free_searches"`
	Categories        []string `json:"categories"`
	QuizPercent       int      `json:"quiz_percent"`
	ShowSeconds       int      `json:"show_seconds"`
	QuizRevealSeconds int      `json:"quiz_reveal_seconds"`
	AnswerSeconds     int      `json:"answer_seconds"`
	HideSeconds       int      `json:"hide_seconds"`
	BatchSize         int      `json:"batch_size"`
	Verify            bool     `json:"verify"`
	LibrarySize       int      `json:"library_size"`
	RefreshDays       int      `json:"refresh_days"`
	MaxBatchesPerDay  int      `json:"max_batches_per_day"`
	MinRefillMinutes  int      `json:"min_refill_minutes"`
	DailyLimitUSD     float64  `json:"daily_limit_usd"`
	TotalLimitUSD     float64  `json:"total_limit_usd"`
	ShowSources       bool     `json:"show_sources"`
	Opacity           int      `json:"opacity"`
	// chat game
	ChatEnabled        bool   `json:"chat_enabled"`
	ChatReplies        bool   `json:"chat_replies"`
	ChatJabs           bool   `json:"chat_jabs"`
	ChatDelayAuto      bool   `json:"chat_delay_auto"`
	ChatDelaySeconds   int    `json:"chat_delay_seconds"`
	ChatQuotaDaily     int    `json:"chat_quota_daily"`
	ChatAllBroadcasts  bool   `json:"chat_all_broadcasts"` // every live broadcast's chat (16:9 + vertical)
	ChatExtraVideoID   string `json:"chat_extra_video_id"` // an extra broadcast by video id
	LeaderboardTitle   string `json:"leaderboard_title"`
	LeaderboardEvery   int    `json:"leaderboard_every"`
	LeaderboardSeconds int    `json:"leaderboard_seconds"`
	LeaderboardSize    int    `json:"leaderboard_size"`
}

// Defaults are the settings of a fresh install.
func Defaults() Settings {
	return Settings{Model: DefaultModel, SearchPrice: 14.0, FreeSearches: true,
		Categories: append([]string(nil), CategoryOrder...), QuizPercent: 35, ShowSeconds: 45,
		QuizRevealSeconds: 20, AnswerSeconds: 15, BatchSize: 20, Verify: true, LibrarySize: 120,
		RefreshDays: 30, MaxBatchesPerDay: 12, MinRefillMinutes: 10, DailyLimitUSD: 3.0,
		ShowSources: true, Opacity: 78, ChatReplies: true, ChatJabs: true, ChatDelayAuto: true,
		ChatDelaySeconds: 30, ChatQuotaDaily: 3000, ChatAllBroadcasts: true, LeaderboardEvery: 8,
		LeaderboardSeconds: 20, LeaderboardSize: 5}
}

// ---- Python-compatible coercion ---------------------------------------------

// truthy is Python's bool().
func truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case float64:
		return x != 0
	case int:
		return x != 0
	case json.Number:
		f, _ := x.Float64()
		return f != 0
	case string:
		return x != ""
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	}
	return true
}

// pyStr is str(value or "").
func pyStr(v any) string {
	if !truthy(v) {
		return ""
	}
	switch x := v.(type) {
	case string:
		return x
	case bool:
		return "True"
	case json.Number:
		return x.String()
	case float64:
		if x == math.Trunc(x) && math.Abs(x) < 1e15 {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'g', -1, 64)
	}
	b, _ := json.Marshal(v)
	return string(b)
}

var spaceRE = regexp.MustCompile(`\s+`)

// cleanText collapses whitespace and cuts to limit characters.
func cleanText(v any, limit int) string {
	s := strings.TrimSpace(spaceRE.ReplaceAllString(pyStr(v), " "))
	if r := []rune(s); len(r) > limit {
		s = string(r[:limit])
	}
	return s
}

// num is _num(): kind int truncates; a bad value gives fallback; lo/hi clamp.
func num(v any, fallback, lo, hi float64, isInt bool) float64 {
	var f float64
	switch x := v.(type) {
	case bool:
		f = map[bool]float64{true: 1}[x]
	case float64:
		f = x
	case int:
		f = float64(x)
	case int64:
		f = float64(x)
	case json.Number:
		if isInt {
			if i, err := strconv.ParseInt(x.String(), 10, 64); err == nil {
				f = float64(i)
				break
			}
		}
		var err error
		if f, err = x.Float64(); err != nil {
			return fallback
		}
	case string:
		s := strings.TrimSpace(x)
		var err error
		if isInt {
			var i int64
			if i, err = strconv.ParseInt(s, 10, 64); err != nil {
				return fallback
			}
			f = float64(i)
		} else if f, err = strconv.ParseFloat(s, 64); err != nil {
			return fallback
		}
	default:
		return fallback
	}
	if math.IsNaN(f) {
		return fallback
	}
	if isInt {
		f = math.Trunc(f)
	}
	return math.Max(lo, math.Min(hi, f))
}

func numInt(v any, fallback, lo, hi int) int {
	return int(num(v, float64(fallback), float64(lo), float64(hi), true))
}

func round(f float64, places int) float64 {
	p := math.Pow(10, float64(places))
	return math.RoundToEven(f*p) / p
}

var (
	customModelRE = regexp.MustCompile(`^[A-Za-z0-9._-]{1,80}$`)
	videoURLRE    = regexp.MustCompile(`(?:v=|youtu\.be/|/live/|/shorts/)([A-Za-z0-9_-]{11})`)
	videoIDRE     = regexp.MustCompile(`^[A-Za-z0-9_-]{11}$`)
)

// VideoID is an 11-character YouTube video id from an id or a
// watch/live/youtu.be URL, or "".
func VideoID(v any) string {
	text := strings.TrimSpace(pyStr(v))
	if m := videoURLRE.FindStringSubmatch(text); m != nil {
		return m[1]
	}
	if videoIDRE.MatchString(text) {
		return text
	}
	return ""
}

// Sanitize turns untrusted input (WebUI, the settings file) into settings.
func Sanitize(raw map[string]any) Settings {
	if raw == nil {
		raw = map[string]any{}
	}
	d := Defaults()
	get := func(k string, def any) any {
		if v, ok := raw[k]; ok {
			return v
		}
		return def
	}
	s := Settings{}
	s.Enabled = truthy(get("enabled", d.Enabled))
	s.LakeName = cleanText(raw["lake_name"], 120)
	s.LakeRegion = cleanText(raw["lake_region"], 160)
	s.Title = cleanText(raw["title"], 60)
	model := strings.TrimSpace(pyStr(get("model", d.Model)))
	if _, ok := modelByID(model); ok || model == "custom" {
		s.Model = model
	} else {
		s.Model = DefaultModel
	}
	if c := strings.TrimSpace(pyStr(raw["custom_model"])); customModelRE.MatchString(c) {
		s.CustomModel = c
	}
	s.CustomPriceIn = num(raw["custom_price_in"], 0, 0, 1000, false)
	s.CustomPriceOut = num(raw["custom_price_out"], 0, 0, 1000, false)
	s.SearchPrice = num(raw["search_price"], d.SearchPrice, 0, 1000, false)
	s.FreeSearches = truthy(get("free_searches", d.FreeSearches))
	if cats, ok := get("categories", nil).([]any); ok {
		for _, c := range cats {
			if cs, ok := c.(string); ok {
				if _, known := Categories[cs]; known {
					s.Categories = append(s.Categories, cs)
				}
			}
		}
	}
	if len(s.Categories) == 0 {
		s.Categories = append([]string(nil), CategoryOrder...)
	}
	s.QuizPercent = numInt(raw["quiz_percent"], d.QuizPercent, 0, 100)
	s.ShowSeconds = numInt(raw["show_seconds"], d.ShowSeconds, 10, 900)
	s.QuizRevealSeconds = numInt(raw["quiz_reveal_seconds"], d.QuizRevealSeconds, 5, 300)
	s.AnswerSeconds = numInt(raw["answer_seconds"], d.AnswerSeconds, 5, 300)
	s.HideSeconds = numInt(raw["hide_seconds"], d.HideSeconds, 0, 3600)
	s.BatchSize = numInt(raw["batch_size"], d.BatchSize, 4, 40)
	s.Verify = truthy(get("verify", d.Verify))
	s.LibrarySize = numInt(raw["library_size"], d.LibrarySize, 10, MaxBank)
	s.RefreshDays = numInt(raw["refresh_days"], d.RefreshDays, 0, 365)
	s.MaxBatchesPerDay = numInt(raw["max_batches_per_day"], d.MaxBatchesPerDay, 1, 48)
	s.MinRefillMinutes = numInt(raw["min_refill_minutes"], d.MinRefillMinutes, 5, 1440)
	s.DailyLimitUSD = round(num(raw["daily_limit_usd"], d.DailyLimitUSD, 0, 1000, false), 4)
	s.TotalLimitUSD = round(num(raw["total_limit_usd"], d.TotalLimitUSD, 0, 100000, false), 4)
	s.ShowSources = truthy(get("show_sources", d.ShowSources))
	s.Opacity = numInt(raw["opacity"], d.Opacity, 0, 100)
	s.ChatEnabled = truthy(get("chat_enabled", d.ChatEnabled))
	s.ChatReplies = truthy(get("chat_replies", d.ChatReplies))
	s.ChatJabs = truthy(get("chat_jabs", d.ChatJabs))
	s.ChatDelayAuto = truthy(get("chat_delay_auto", d.ChatDelayAuto))
	s.ChatDelaySeconds = numInt(raw["chat_delay_seconds"], d.ChatDelaySeconds, 0, 120)
	s.ChatQuotaDaily = numInt(raw["chat_quota_daily"], d.ChatQuotaDaily, 0, 10000)
	s.ChatAllBroadcasts = truthy(get("chat_all_broadcasts", d.ChatAllBroadcasts))
	s.ChatExtraVideoID = VideoID(raw["chat_extra_video_id"])
	s.LeaderboardTitle = cleanText(raw["leaderboard_title"], 50)
	s.LeaderboardEvery = numInt(raw["leaderboard_every"], d.LeaderboardEvery, 0, 100)
	s.LeaderboardSeconds = numInt(raw["leaderboard_seconds"], d.LeaderboardSeconds, 5, 120)
	s.LeaderboardSize = numInt(raw["leaderboard_size"], d.LeaderboardSize, 3, 10)
	return s
}

// AsMap is the loose form Sanitize accepts.
func (s Settings) AsMap() map[string]any {
	data, _ := json.Marshal(s)
	var m map[string]any
	_ = json.Unmarshal(data, &m)
	return m
}

// ModelID is the Gemini model to call.
func (s Settings) ModelID() string {
	if s.Model == "custom" {
		if s.CustomModel != "" {
			return s.CustomModel
		}
		return DefaultModel
	}
	return s.Model
}

// Pricing is the chosen model's prices with the operator's overrides.
func (s Settings) Pricing() Model {
	if s.Model == "custom" {
		return Model{ID: s.ModelID(), In: s.CustomPriceIn, Out: s.CustomPriceOut, Search: s.SearchPrice,
			SearchUnit: "query", FreeSearch: 0, FreePeriod: "month"}
	}
	p, _ := modelByID(s.Model)
	if s.SearchPrice > 0 {
		p.Search = s.SearchPrice
	}
	if !s.FreeSearches {
		p.FreeSearch = 0
	}
	return p
}

// ---- small helpers -------------------------------------------------------------

// Day is the local date (the usage ledger and batches count per day).
func Day(t time.Time) string { return t.Format("2006-01-02") }

// Month is the local month.
func Month(t time.Time) string { return t.Format("2006-01") }

var wordRE = regexp.MustCompile(`[a-z0-9]+`)

// Norm is lower-case words only, for de-duplication and matching.
func Norm(text string) string {
	return strings.Join(wordRE.FindAllString(strings.ToLower(text), -1), " ")
}
