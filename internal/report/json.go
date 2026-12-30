package report

import (
	"bytes"
	"encoding/json"
	"time"

	"github.com/LucaFlorinMihai/migcheck/internal/estimate"
)

// The JSON report has its own types, so that its field names do not change with
// the ones of package estimate. Durations are whole milliseconds. Tables keep
// their schema and locks their pg_locks names.

type jsonResult struct {
	Migration  string          `json:"migration"`
	Status     string          `json:"status"`
	MaxBlockMS int64           `json:"max_block_ms"`
	Statements []jsonStatement `json:"statements"`
	Load       *jsonLoad       `json:"load,omitempty"`
	Warnings   []string        `json:"warnings"`
	FailedSQL  string          `json:"failed_sql,omitempty"`
	FailedCode string          `json:"failed_code,omitempty"`
	Error      string          `json:"error,omitempty"`
	Hint       string          `json:"hint,omitempty"`
}

type jsonStatement struct {
	SQL       string     `json:"sql"`
	Locks     []jsonLock `json:"locks"`
	Rewritten []string   `json:"rewritten"`
	// SizeTable and Rows are absent if no table of known size is concerned.
	SizeTable  string    `json:"size_table,omitempty"`
	Rows       *jsonRows `json:"rows,omitempty"`
	SmallMS    int64     `json:"small_ms"`
	LargeMS    int64     `json:"large_ms"`
	EstimateMS int64     `json:"estimate_ms"`
	Grows      bool      `json:"grows"`
	Sampled    bool      `json:"sampled"`
}

type jsonLock struct {
	Table        string `json:"table"`
	Mode         string `json:"mode"`
	BlocksReads  bool   `json:"blocks_reads"`
	BlocksWrites bool   `json:"blocks_writes"`
	EstimateMS   int64  `json:"estimate_ms"`
}

type jsonRows struct {
	Small      int64 `json:"small"`
	Large      int64 `json:"large"`
	Production int64 `json:"production"`
	Assumed    bool  `json:"assumed"`
}

type jsonLoad struct {
	Rows    int64 `json:"rows"`
	Total   int   `json:"total"`
	Delayed int   `json:"delayed"`
	Failed  int   `json:"failed"`
}

func renderJSON(r estimate.Result) ([]byte, error) {
	result := jsonResult{
		Migration:  r.Migration,
		Status:     string(r.Status),
		MaxBlockMS: milliseconds(r.MaxBlock),
		// Empty slices are written as [], not null.
		Statements: []jsonStatement{},
		Warnings:   append([]string{}, r.Warnings...),
		FailedSQL:  r.FailedSQL,
		FailedCode: r.FailedCode,
		Error:      r.Error,
		Hint:       r.Hint,
	}
	for _, s := range r.Statements {
		statement := jsonStatement{
			SQL:        s.SQL,
			Locks:      []jsonLock{},
			Rewritten:  append([]string{}, s.Rewritten...),
			SizeTable:  s.SizeTable,
			SmallMS:    milliseconds(s.Small),
			LargeMS:    milliseconds(s.Large),
			EstimateMS: milliseconds(s.Estimate),
			Grows:      s.Grows,
			Sampled:    s.Sampled,
		}
		if s.SizeTable != "" {
			statement.Rows = &jsonRows{s.Sizes.Small, s.Sizes.Large, s.Sizes.Prod, s.Sizes.Assumed}
		}
		for _, l := range s.Locks {
			statement.Locks = append(statement.Locks,
				jsonLock{l.Table, l.Mode, l.BlocksReads, l.BlocksWrites, milliseconds(l.Estimate)})
		}
		result.Statements = append(result.Statements, statement)
	}
	if r.Load != nil {
		result.Load = &jsonLoad{r.Load.Rows, r.Load.Total, r.Load.Delayed, r.Load.Failed}
	}

	var b bytes.Buffer
	encoder := json.NewEncoder(&b)
	encoder.SetEscapeHTML(false) // SQL is full of < and >
	encoder.SetIndent("", "  ")
	err := encoder.Encode(result)
	return b.Bytes(), err
}

func milliseconds(d time.Duration) int64 {
	return d.Round(time.Millisecond).Milliseconds()
}
