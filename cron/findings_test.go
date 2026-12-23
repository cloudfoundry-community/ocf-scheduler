package cron

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/cloudfoundry-community/ocf-scheduler/core"
)

func TestParseFindings(t *testing.T) {
	at := func(offset int) *int { return &offset }
	for _, tt := range []struct {
		expression string
		want       []core.Finding
	}{
		{"60 * 32 13 *", []core.Finding{
			{Field: "minute", Value: "60", ValidRange: "0-59", Offset: at(0), Message: "minute: 60 is out of range, valid values are 0 through 59"},
			{Field: "day-of-month", Value: "32", ValidRange: "1-31", Offset: at(5), Message: "day of the month: 32 is out of range, valid values are 1 through 31"},
			{Field: "month", Value: "13", ValidRange: "1-12", Offset: at(8), Message: "month: 13 is out of range, valid values are 1 through 12"},
		}},
		{"CRON_TZ=UTC 60 * * * *", []core.Finding{
			{Field: "minute", Value: "60", ValidRange: "0-59", Offset: at(12), Message: "minute: 60 is out of range, valid values are 0 through 59"},
		}},
		{"0 0 * * MOM", []core.Finding{
			{Field: "day-of-week", Value: "MOM", ValidRange: "0-7", Offset: at(8), Message: `day of the week: "MOM" is not a number or a name`},
		}},
		{"* * * *", []core.Finding{
			{Offset: at(7), Message: "found 4 fields, expected 5 through 7"},
		}},
		{"@dayly", []core.Finding{
			{Field: "descriptor", Value: "@dayly", Offset: at(0), Message: `unknown descriptor "@dayly", did you mean "@daily"?`},
		}},
		{"CRON_TZ=Nope/Zone 0 0 * * *", []core.Finding{
			{Field: "time zone", Value: "Nope/Zone", Offset: at(8), Message: `unknown time zone "Nope/Zone"`},
		}},
		{`CRON_TZ="UTC 0 0 * * *`, []core.Finding{
			{Field: "time zone", Value: `"UTC`, Offset: at(8), Message: `time zone "\"UTC": invalid character '"' at position 0 in timezone`},
		}},
		{"@every 5x", []core.Finding{
			{Field: "@every", Value: "5x", Offset: at(7), Message: `"5x" is not a duration such as 1h30m`},
		}},
		{"@every 100ms", []core.Finding{
			{Field: "@every", Value: "100ms", Offset: at(7), Message: "100ms is shorter than the minimum, 1s"},
		}},
	} {
		t.Run(tt.expression, func(t *testing.T) {
			for i := range tt.want {
				tt.want[i].Code = "parse_error"
			}
			got := Analyze(tt.expression, "", 0, 0, Rules{}, now).Result.Errors
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got\n%s\nwant\n%s", show(got), show(tt.want))
			}
		})
	}
}

// go-cron reports an over-long expression with all of the excess text.
func TestParseFindingsLeavesOutAnOverlongExpression(t *testing.T) {
	got := Analyze(strings.Repeat("*", 2000), "", 0, 0, Rules{}, now).Result.Errors
	if len(got) != 1 || got[0].Value != "" || got[0].Offset != nil ||
		!strings.HasPrefix(got[0].Message, "the spec is 2000 bytes long, the limit is 1024") || len(got[0].Message) > 200 {
		t.Errorf("got\n%s", show(got))
	}
}

func TestParseFindingsKeepsAnUnknownError(t *testing.T) {
	want := []core.Finding{{Code: "parse_error", Message: "boom"}}
	if got := parseFindings(errors.New("boom")); !reflect.DeepEqual(got, want) {
		t.Errorf("got\n%s\nwant\n%s", show(got), show(want))
	}
}

func show(findings []core.Finding) string {
	encoded, err := json.MarshalIndent(findings, "", "  ")
	if err != nil {
		return err.Error()
	}
	return string(encoded)
}
