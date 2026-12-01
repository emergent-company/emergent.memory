package migrate

import (
	"bytes"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

// TestNoticeLine pins the exact shape an operator sees: severity, message, and
// the server's DETAIL/HINT when it supplied them.
func TestNoticeLine(t *testing.T) {
	tests := []struct {
		name   string
		notice *pgconn.Notice
		want   string
	}{
		{
			name:   "notice prints severity and message",
			notice: &pgconn.Notice{Severity: "NOTICE", SeverityUnlocalized: "NOTICE", Message: "00330: retired duplicate type Gadget as Gadget~superseded-aaaaaaaa in project p"},
			want:   "NOTICE: 00330: retired duplicate type Gadget as Gadget~superseded-aaaaaaaa in project p\n",
		},
		{
			name:   "info is not hidden",
			notice: &pgconn.Notice{Severity: "INFO", SeverityUnlocalized: "INFO", Message: "00330: no exact duplicate type names found; nothing retired"},
			want:   "INFO: 00330: no exact duplicate type names found; nothing retired\n",
		},
		{
			name:   "detail and hint follow the message",
			notice: &pgconn.Notice{Severity: "NOTICE", SeverityUnlocalized: "NOTICE", Message: "resolve the pair", Detail: "person and Person", Hint: "run emergent-schemaregistry"},
			want:   "NOTICE: resolve the pair\nDETAIL: person and Person\nHINT: run emergent-schemaregistry\n",
		},
		{
			name:   "localised severity loses to the stable label",
			notice: &pgconn.Notice{Severity: "AVIS", SeverityUnlocalized: "NOTICE", Message: "00330: report"},
			want:   "NOTICE: 00330: report\n",
		},
		{
			name:   "missing severity still reads as a notice",
			notice: &pgconn.Notice{Message: "00330: report"},
			want:   "NOTICE: 00330: report\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := noticeLine(tt.notice); got != tt.want {
				t.Fatalf("noticeLine() = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestNoticeHandlerWritesToTheWriter drives the handler the way pgx does and
// pins that nothing is swallowed and no Detail/Hint line leaks when absent.
func TestNoticeHandlerWritesToTheWriter(t *testing.T) {
	var buf bytes.Buffer
	handler := NoticeHandler(&buf)

	handler(nil, &pgconn.Notice{Severity: "NOTICE", SeverityUnlocalized: "NOTICE", Message: "first"})
	handler(nil, &pgconn.Notice{Severity: "INFO", SeverityUnlocalized: "INFO", Message: "second"})

	got := buf.String()
	for _, want := range []string{"NOTICE: first\n", "INFO: second\n"} {
		if !strings.Contains(got, want) {
			t.Fatalf("handler output %q does not contain %q", got, want)
		}
	}
	if strings.Contains(got, "DETAIL:") || strings.Contains(got, "HINT:") {
		t.Fatalf("handler invented detail/hint lines: %q", got)
	}
}
