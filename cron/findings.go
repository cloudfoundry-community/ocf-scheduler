package cron

import (
	"errors"
	"fmt"
	"strings"

	cron "github.com/netresearch/go-cron"

	"github.com/cloudfoundry-community/ocf-scheduler/core"
)

// parseFindings returns one finding for each mistake in the error go-cron
// gave for an expression.
func parseFindings(err error) []core.Finding {
	var mistakes *cron.ParseErrors
	if !errors.As(err, &mistakes) || len(*mistakes) == 0 {
		return []core.Finding{{Code: "parse_error", Message: err.Error()}}
	}

	findings := []core.Finding{}
	for _, mistake := range *mistakes {
		finding := core.Finding{
			Code:    "parse_error",
			Message: mistake.Message(),
			Field:   fieldName(mistake),
		}
		// go-cron gives all of the excess text for an over-long expression.
		if mistake.Kind != cron.ErrSpecTooLong {
			finding.Value = mistake.Got
			if mistake.Offset >= 0 {
				finding.Offset = &mistake.Offset
			}
		}
		if mistake.Field != "" && mistake.Max > 0 {
			finding.ValidRange = fmt.Sprintf("%d-%d", mistake.Min, mistake.Max)
		}
		findings = append(findings, finding)
	}
	return findings
}

func fieldName(mistake *cron.ParseError) string {
	if mistake.Field != "" {
		return strings.ReplaceAll(mistake.Field, "_", "-")
	}
	switch mistake.Kind {
	case cron.ErrTimeZoneInvalid, cron.ErrTimeZoneUnknown:
		return "time zone"
	case cron.ErrDescriptorUnknown:
		return "descriptor"
	case cron.ErrDurationInvalid, cron.ErrIntervalTooShort:
		return "@every"
	}
	return ""
}
