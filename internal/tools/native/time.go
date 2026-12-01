// Package native holds first-party tools with no external dependencies.
package native

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
	_ "time/tzdata" // the host may not ship a zone database

	"nanoagent/internal/tools"
)

type Clock struct {
	Local *time.Location
	Now   func() time.Time
}

// TimeData is the structured result, shared with the deterministic formatter.
type TimeData struct {
	Date     string `json:"date"`
	Weekday  string `json:"weekday"`
	Time     string `json:"time"`
	Timezone string `json:"timezone"`
	Offset   string `json:"utc_offset"`
}

func (Clock) Spec() tools.ToolSpec {
	return tools.ToolSpec{
		Name:        "get_time",
		Description: "Current date and time.",
		Schema: json.RawMessage(`{"type":"object","additionalProperties":false,"properties":` +
			`{"timezone":{"type":"string","maxLength":64,"description":"IANA zone; omit for local"}}}`),
		ReadOnly: true,
		Tags:     []string{"clock"},
	}
}

func (c Clock) Execute(_ context.Context, args json.RawMessage) (tools.ToolResult, error) {
	var in struct {
		Timezone string `json:"timezone"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return tools.ToolResult{}, tools.ErrInvalidArgs
	}
	loc := c.Local
	if in.Timezone != "" {
		l, err := time.LoadLocation(in.Timezone)
		if err != nil {
			return tools.ToolResult{}, fmt.Errorf("%w: unknown timezone", tools.ErrInvalidArgs)
		}
		loc = l
	}
	t := c.Now().In(loc)
	b, err := json.Marshal(TimeData{
		Date: t.Format("2006-01-02"), Weekday: t.Weekday().String(), Time: t.Format("15:04"),
		Timezone: loc.String(), Offset: t.Format("-07:00"),
	})
	if err != nil {
		return tools.ToolResult{}, err
	}
	return tools.ToolResult{Data: b, Text: string(b)}, nil
}
