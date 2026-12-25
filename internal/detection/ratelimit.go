package detection

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// RateLimitStatus represents the rate limit state of a pane
type RateLimitStatus struct {
	IsLimited bool
	ResetsAt  string    // Original string like "2pm", "10:30am", "3h 10m"
	ResetTime time.Time // Parsed reset time (local)
	TimeUntil time.Duration
	MenuShown bool // Blocking picker visible (need to select option 2)
}

// limitPrefix matches "You've hit your limit", the newer "You've hit your
// weekly limit" / "You've hit your 5-hour limit", and the status-bar
// "Limit reached" wording.
const limitPrefix = `(?:hit\s+your\s+(?:\S+\s+)?limit|limit\s+reached)`

// Reset-time patterns, ordered by specificity.
//
//	0: TZ-aware absolute, e.g. "You've hit your limit · resets 7:10pm (America/Sao_Paulo)"
//	1: status-line relative, e.g. "Usage ⚠ Limit reached (resets in 3h 10m)" / "(resets in 47m)"
//	2: bare absolute, e.g. "You've hit your limit · resets 10pm"
//	3: bare absolute, "limit reached" prefix
//	4: minutes-remaining, e.g. "(resets 8m)"
//	5: TZ-aware date+time, e.g. "You've hit your weekly limit · resets Dec 26, 5pm (America/Sao_Paulo)"
//	6: status-line relative with days, e.g. "Usage ⚠ Limit reached (resets in 1d 3h)"
var rateLimitPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)` + limitPrefix + `[^\n]*?resets?\s+(\d{1,2}(?::\d{2})?\s*[ap]m)\s*\(([A-Za-z_/+\-0-9]+)\)`),
	regexp.MustCompile(`(?i)` + limitPrefix + `[^\n]*?resets?\s+in\s+(?:(\d+)\s*h\s*)?(\d+)\s*m\b`),
	regexp.MustCompile(`(?i)hit\s+your\s+(?:\S+\s+)?limit.*?resets?\s+(\d{1,2}(?::\d{2})?\s*[ap]m)`),
	regexp.MustCompile(`(?i)limit\s+reached.*?resets?\s+(\d{1,2}(?::\d{2})?\s*[ap]m)`),
	regexp.MustCompile(`(?i)` + limitPrefix + `.*?resets?\s+(\d{1,3})m\b`),
	regexp.MustCompile(`(?i)` + limitPrefix + `[^\n]*?resets?\s+([a-z]{3,9}\s+\d{1,2},\s*\d{1,2}(?::\d{2})?\s*[ap]m)\s*\(([A-Za-z_/+\-0-9]+)\)`),
	regexp.MustCompile(`(?i)` + limitPrefix + `[^\n]*?resets?\s+in\s+(\d+)\s*d\b(?:\s*(\d+)\s*h\b)?(?:\s*(\d+)\s*m\b)?`),
}

// Picker shown by Claude Code v2.1.x after hitting the rate limit:
//
//	What do you want to do?
//	  ❯ 1. Upgrade your plan
//	    2. Stop and wait for limit to reset
//	  Enter to confirm · Esc to cancel
var (
	menuPattern       = regexp.MustCompile(`(?i)stop\s+and\s+wait\s+for\s+limit\s+to\s+reset`)
	menuFooterPattern = regexp.MustCompile(`(?i)enter\s+to\s+confirm\s*[·•]\s*esc\s+to\s+cancel`)
	// Live limit indicator — the status-bar line Claude Code paints when it
	// currently believes itself rate-limited. Requires Context + Usage + ⚠
	// on the same line so the pattern can't match diff text, test fixtures,
	// or chat history that merely quotes "limit reached".
	liveIndicator = regexp.MustCompile(`(?i)Context[^\n]*Usage[^\n]*⚠\s*(?:limit\s+reached|rate\s+limited)`)
)

// captureTail returns the last n lines of content for "is this rendered now"
// checks (status bar + picker live near the bottom of the viewport).
func captureTail(content string, n int) string {
	lines := strings.Split(content, "\n")
	start := len(lines) - n
	if start < 0 {
		start = 0
	}
	return strings.Join(lines[start:], "\n")
}

// menuActive reports whether the picker is currently rendered (not merely
// quoted in chat history). Requires both the menu row and the footer line in
// the bottom of the capture.
func menuActive(content string) bool {
	tail := captureTail(content, 25)
	return menuFooterPattern.MatchString(tail) && menuPattern.MatchString(tail)
}

// liveLimited reports whether the pane is *currently* rate-limited — the ⚠
// indicator visible in the status bar, or the picker actively rendered.
func liveLimited(content string) bool {
	if menuActive(content) {
		return true
	}
	return liveIndicator.MatchString(captureTail(content, 25))
}

// CheckRateLimit inspects pane content and returns the rate-limit state.
// Rate-limit liveness is gated on the ⚠ status-bar indicator or an actively
// rendered picker — chat-history quotes of past limit messages do NOT trigger.
func CheckRateLimit(content string) RateLimitStatus {
	if !liveLimited(content) {
		return RateLimitStatus{}
	}
	menu := menuActive(content)

	var match []string
	patternIdx := -1
	for i, pattern := range rateLimitPatterns {
		match = pattern.FindStringSubmatch(content)
		if match != nil {
			patternIdx = i
			break
		}
	}

	if match == nil {
		return RateLimitStatus{IsLimited: true, MenuShown: menu}
	}

	now := time.Now()

	switch patternIdx {
	case 0:
		resetStr := match[1]
		tzName := match[2]
		loc, err := time.LoadLocation(tzName)
		if err != nil {
			loc = now.Location()
		}
		resetTime, perr := parseResetTimeInLocation(resetStr, loc)
		if perr != nil {
			return RateLimitStatus{IsLimited: true, ResetsAt: resetStr, MenuShown: menu}
		}
		resetTime = adjustForDayRollover(resetTime, now)
		return RateLimitStatus{
			IsLimited: true,
			ResetsAt:  resetStr,
			ResetTime: resetTime,
			TimeUntil: resetTime.Sub(now),
			MenuShown: menu,
		}

	case 1:
		var hours int
		if match[1] != "" {
			hours, _ = strconv.Atoi(match[1])
		}
		minutes, _ := strconv.Atoi(match[2])
		dur := time.Duration(hours)*time.Hour + time.Duration(minutes)*time.Minute
		resetTime := now.Add(dur)
		var resetStr string
		if hours > 0 {
			resetStr = strconv.Itoa(hours) + "h " + strconv.Itoa(minutes) + "m"
		} else {
			resetStr = strconv.Itoa(minutes) + "m"
		}
		return RateLimitStatus{
			IsLimited: true,
			ResetsAt:  resetStr,
			ResetTime: resetTime,
			TimeUntil: dur,
			MenuShown: menu,
		}

	case 4:
		resetStr := match[1]
		minutes, err := strconv.Atoi(resetStr)
		if err != nil {
			return RateLimitStatus{IsLimited: true, ResetsAt: resetStr + "m", MenuShown: menu}
		}
		resetTime := now.Add(time.Duration(minutes) * time.Minute)
		return RateLimitStatus{
			IsLimited: true,
			ResetsAt:  resetStr + "m",
			ResetTime: resetTime,
			TimeUntil: time.Duration(minutes) * time.Minute,
			MenuShown: menu,
		}

	case 5:
		resetStr := match[1]
		tzName := match[2]
		loc, err := time.LoadLocation(tzName)
		if err != nil {
			loc = now.Location()
		}
		resetTime, perr := parseMonthDayTime(resetStr, loc)
		if perr != nil {
			return RateLimitStatus{IsLimited: true, ResetsAt: resetStr, MenuShown: menu}
		}
		return RateLimitStatus{
			IsLimited: true,
			ResetsAt:  resetStr,
			ResetTime: resetTime,
			TimeUntil: resetTime.Sub(now),
			MenuShown: menu,
		}

	case 6:
		var days, hours, minutes int
		if match[1] != "" {
			days, _ = strconv.Atoi(match[1])
		}
		if match[2] != "" {
			hours, _ = strconv.Atoi(match[2])
		}
		if match[3] != "" {
			minutes, _ = strconv.Atoi(match[3])
		}
		dur := time.Duration(days)*24*time.Hour +
			time.Duration(hours)*time.Hour +
			time.Duration(minutes)*time.Minute
		resetTime := now.Add(dur)
		parts := make([]string, 0, 3)
		if days > 0 {
			parts = append(parts, strconv.Itoa(days)+"d")
		}
		if hours > 0 {
			parts = append(parts, strconv.Itoa(hours)+"h")
		}
		if minutes > 0 {
			parts = append(parts, strconv.Itoa(minutes)+"m")
		}
		return RateLimitStatus{
			IsLimited: true,
			ResetsAt:  strings.Join(parts, " "),
			ResetTime: resetTime,
			TimeUntil: dur,
			MenuShown: menu,
		}

	default:
		resetStr := match[1]
		resetTime, err := parseResetTimeInLocation(resetStr, now.Location())
		if err != nil {
			return RateLimitStatus{IsLimited: true, ResetsAt: resetStr, MenuShown: menu}
		}
		resetTime = adjustForDayRollover(resetTime, now)
		return RateLimitStatus{
			IsLimited: true,
			ResetsAt:  resetStr,
			ResetTime: resetTime,
			TimeUntil: resetTime.Sub(now),
			MenuShown: menu,
		}
	}
}

// adjustForDayRollover bumps a reset time forward 24h when wall-clock time
// has already passed today by more than one hour. Within the last hour it
// stays as-is so HasReset() can trigger immediately.
func adjustForDayRollover(t, now time.Time) time.Time {
	if now.Sub(t) > time.Hour {
		return t.Add(24 * time.Hour)
	}
	return t
}

// parseResetTimeInLocation parses "2pm" / "10:30am" / "3 pm" in the given location.
// Returned time is in local time for direct comparison with time.Now().
func parseResetTimeInLocation(s string, loc *time.Location) (time.Time, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	now := time.Now().In(loc)

	formats := []string{"3:04pm", "3:04 pm", "3pm", "3 pm"}
	for _, format := range formats {
		t, err := time.ParseInLocation(format, s, loc)
		if err == nil {
			combined := time.Date(now.Year(), now.Month(), now.Day(),
				t.Hour(), t.Minute(), 0, 0, loc)
			return combined.In(time.Local), nil
		}
	}

	isPM := strings.Contains(s, "pm")
	clean := strings.ReplaceAll(strings.ReplaceAll(s, "am", ""), "pm", "")
	clean = strings.TrimSpace(clean)

	var hour, minute int
	if strings.Contains(clean, ":") {
		parts := strings.Split(clean, ":")
		hour, _ = strconv.Atoi(parts[0])
		minute, _ = strconv.Atoi(parts[1])
	} else {
		hour, _ = strconv.Atoi(clean)
	}
	if isPM && hour != 12 {
		hour += 12
	} else if !isPM && hour == 12 {
		hour = 0
	}

	combined := time.Date(now.Year(), now.Month(), now.Day(),
		hour, minute, 0, 0, loc)
	return combined.In(time.Local), nil
}

// monthIndex maps a (lowercase, at least 3 chars) month name to time.Month.
var monthIndex = map[string]time.Month{
	"jan": time.January, "feb": time.February, "mar": time.March,
	"apr": time.April, "may": time.May, "jun": time.June,
	"jul": time.July, "aug": time.August, "sep": time.September,
	"oct": time.October, "nov": time.November, "dec": time.December,
}

// dateTimePattern matches "Dec 26, 5pm" / "Jan 2, 10:30am".
var dateTimePattern = regexp.MustCompile(`(?i)^\s*([a-z]{3,9})\s+(\d{1,2}),?\s+(\d{1,2})(?::(\d{2}))?\s*(am|pm)?\s*$`)

// parseMonthDayTime parses a reset spec like "Dec 26, 5pm" in the given
// location. The year is inferred from now, rolling forward when the date has
// already passed this year (e.g. "Jan 2" read in late December).
func parseMonthDayTime(s string, loc *time.Location) (time.Time, error) {
	m := dateTimePattern.FindStringSubmatch(strings.ToLower(strings.TrimSpace(s)))
	if m == nil {
		return time.Time{}, fmt.Errorf("unparseable date-time %q", s)
	}
	mon, ok := monthIndex[m[1][:3]]
	if !ok {
		return time.Time{}, fmt.Errorf("unknown month %q", m[1])
	}
	day, _ := strconv.Atoi(m[2])
	hour, _ := strconv.Atoi(m[3])
	minute := 0
	if m[4] != "" {
		minute, _ = strconv.Atoi(m[4])
	}
	ap := strings.ToLower(m[5])
	if ap == "pm" && hour != 12 {
		hour += 12
	} else if ap == "am" && hour == 12 {
		hour = 0
	}
	now := time.Now().In(loc)
	t := time.Date(now.Year(), mon, day, hour, minute, 0, 0, loc)
	if now.Sub(t) > 10*24*time.Hour {
		t = t.AddDate(1, 0, 0)
	}
	return t.In(time.Local), nil
}

// HasReset reports whether the parsed reset time has elapsed.
func (r RateLimitStatus) HasReset() bool {
	if !r.IsLimited || r.ResetTime.IsZero() {
		return false
	}
	return time.Now().After(r.ResetTime)
}
