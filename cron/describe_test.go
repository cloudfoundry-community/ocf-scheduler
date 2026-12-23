package cron

import "testing"

func TestDescriptions(t *testing.T) {
	for _, tt := range []struct{ expression, description, note string }{
		{"0 9 * * MON-FRI", "at 9 am on Monday thru Friday", ""},
		// The time zone has a field of its own, so descriptions leave it out.
		{"CRON_TZ=UTC 0 2 * * *", "at 2 am every day", ""},
		{`CRON_TZ="America/New_York" 0 9 * * *`, "at 9 am every day", ""},
		{"CRON_TZ=UTC @daily", "at midnight every day", ""},
		{"CRON_TZ=UTC  @every 5m", "every 5m from when scheduling started", ""},
		{"CRON_TZ=UTC 0 0 ? * MON", "at 12 am on Monday", ""},
		{"0 0 13 * FRI", "at 12 am on the 13th of the month when it falls on Friday", ""},
		{"0 0 * * 5L", "at 12 am on the last Friday", ""},
		{"@every_aligned 10m", "every 10m from Unix epoch", ""},
		{"H/15 * * * *",
			"4 runs in every hour, 15 minutes apart, starting from a fixed minute; the hash key fixes the minute",
			"at minutes h, h+15, h+30, and h+45 past the hour, where h is a fixed minute from 0 to 14"},
		{"60 * * * *", "", ""},
	} {
		r := Analyze(tt.expression, "", 0, 0, Rules{}, now).Result
		if r.Description != tt.description || r.DescriptionNote != tt.note {
			t.Errorf("%q: got %q, note %q; want %q, note %q", tt.expression, r.Description, r.DescriptionNote, tt.description, tt.note)
		}
	}
}
