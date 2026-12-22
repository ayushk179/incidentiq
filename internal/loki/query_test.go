package loki

import (
	"testing"
	"time"
)

func TestQueryLogQL(t *testing.T) {
	t.Parallel()
	start := time.Unix(100, 0)
	end := time.Unix(200, 0)

	tests := []struct {
		name    string
		q       Query
		want    string
		wantErr bool
	}{
		{
			name: "service only",
			q:    Query{Service: "order-service", Start: start, End: end},
			want: `{service="order-service"}`,
		},
		{
			name: "service and level",
			q:    Query{Service: "order-service", Level: LevelError, Start: start, End: end},
			want: `{service="order-service", level="ERROR"}`,
		},
		{
			name: "request id: cheap substring filter first, then exact json match",
			q:    Query{Service: "payment-service", RequestID: "req-1", Start: start, End: end},
			want: `{service="payment-service"} |= "req-1" | json | request_id="req-1"`,
		},
		{
			name: "contains filters, empty ones skipped",
			q:    Query{Service: "s", Contains: []string{"timeout", "", "db"}, Start: start, End: end},
			want: `{service="s"} |= "timeout" |= "db"`,
		},
		{
			name: "all filters",
			q:    Query{Service: "s", Level: LevelError, RequestID: "r", Contains: []string{"x"}, Start: start, End: end},
			want: `{service="s", level="ERROR"} |= "r" |= "x" | json | request_id="r"`,
		},
		{
			// An attacker-controlled request ID must stay one string literal.
			name: "injection attempt is escaped",
			q:    Query{Service: "s", RequestID: `x"} or {service=~".+`, Start: start, End: end},
			want: `{service="s"} |= "x\"} or {service=~\".+" | json | request_id="x\"} or {service=~\".+"`,
		},
		{
			name: "backslash and newline escaped",
			q:    Query{Service: "s", Contains: []string{"a\\b\nc"}, Start: start, End: end},
			want: `{service="s"} |= "a\\b\nc"`,
		},
		{name: "missing service", q: Query{Start: start, End: end}, wantErr: true},
		{name: "empty window", q: Query{Service: "s", Start: start, End: start}, wantErr: true},
		{name: "reversed window", q: Query{Service: "s", Start: end, End: start}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := tt.q.LogQL()
			if tt.wantErr {
				if err == nil {
					t.Fatalf("want error, got %q", got)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Errorf("LogQL()\n got: %s\nwant: %s", got, tt.want)
			}
		})
	}
}
