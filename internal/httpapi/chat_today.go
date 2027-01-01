package httpapi

import (
	"net/http"
	"strings"
	"time"
)

// headerTimeZone is the time zone of the person's browser, an IANA name such
// as America/Denver. Chat sends it with a message and when a call is prepared.
const headerTimeZone = "X-Janus-Time-Zone"

// chatZone is where the person is: by their browser, else by their own
// setting, else UTC. Every date a chat model is told, and every date it names,
// is a day there.
func chatZone(r *http.Request) *time.Location {
	zones := []string{r.Header.Get(headerTimeZone)}
	if user := UserFrom(r.Context()); user != nil {
		zones = append(zones, user.Timezone)
	}
	for _, name := range zones {
		if name = strings.TrimSpace(name); name == "" || name == "Local" || len(name) > 64 {
			continue
		}
		if zone, err := time.LoadLocation(name); err == nil {
			return zone
		}
	}
	return time.UTC
}

// chatDayStart is the first moment of a day in zone. Where clocks go forward
// at midnight that is one o'clock; where they go back, midnight comes twice.
func chatDayStart(year int, month time.Month, day int, zone *time.Location) time.Time {
	date := time.Date(year, month, day, 12, 0, 0, 0, zone) // also makes December 32 January 1
	t := time.Date(date.Year(), date.Month(), date.Day(), 0, 0, 0, 0, zone)
	if t.Day() != date.Day() {
		t = t.Add(time.Hour)
	}
	if before := t.Add(-time.Hour); before.Day() == date.Day() {
		t = before
	}
	return t
}

// chatToday tells the chat model the date where the person is (chatZone).
// Without it a model takes the last year it was trained on for the present,
// searches for that year, and calls old news new.
//
// It is the last thing in the system message, and only the day: providers
// reuse what they read before up to the first difference, so a time of day
// would make them read the whole chat again with every message.
func chatToday(r *http.Request, now time.Time) string {
	where := chatZone(r)
	return "Today is " + now.In(where).Format("Monday, January 2, 2006") + " (time zone: " + where.String() + "). " +
		"Go by this date for anything recent and when you search. Where the instructions above say otherwise, follow them."
}
