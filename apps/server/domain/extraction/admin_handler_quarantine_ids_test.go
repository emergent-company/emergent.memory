package extraction

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

// TestBindQuarantineIDs pins the validation both quarantine bulk actions share.
// The ids land in a `uuid` column, so without this a malformed id fails the
// whole batch as a 500; and every accepted row costs a graph write, so the list
// needs a bound rather than one request doing unbounded work.
func TestBindQuarantineIDs(t *testing.T) {
	bind := func(t *testing.T, body string) ([]string, error) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		return bindQuarantineIDs(echo.New().NewContext(req, rec))
	}

	statusOf := func(t *testing.T, err error) int {
		t.Helper()
		appErr, ok := errors.AsType[*apperror.Error](err)
		require.True(t, ok, "want an apperror, got %v", err)
		return appErr.HTTPStatus
	}

	t.Run("empty", func(t *testing.T) {
		_, err := bind(t, `{}`)
		require.Error(t, err)
		require.Equal(t, http.StatusBadRequest, statusOf(t, err))
	})

	t.Run("malformed id is a bad request, not a server error", func(t *testing.T) {
		_, err := bind(t, `{"ids":["not-a-uuid"]}`)
		require.Error(t, err)
		require.Equal(t, http.StatusBadRequest, statusOf(t, err))
		require.Contains(t, err.Error(), "UUIDs")
	})

	t.Run("over the batch cap", func(t *testing.T) {
		ids := make([]string, 0, quarantineBatchMaxIDs+1)
		for i := 0; i < quarantineBatchMaxIDs+1; i++ {
			ids = append(ids, `"`+uuid.NewString()+`"`)
		}
		_, err := bind(t, `{"ids":[`+strings.Join(ids, ",")+`]}`)
		require.Error(t, err)
		require.Equal(t, http.StatusBadRequest, statusOf(t, err))
		require.Contains(t, err.Error(), strconv.Itoa(quarantineBatchMaxIDs))
	})

	t.Run("exactly at the cap is accepted", func(t *testing.T) {
		ids := make([]string, 0, quarantineBatchMaxIDs)
		for i := 0; i < quarantineBatchMaxIDs; i++ {
			ids = append(ids, `"`+uuid.NewString()+`"`)
		}
		got, err := bind(t, `{"ids":[`+strings.Join(ids, ",")+`]}`)
		require.NoError(t, err)
		require.Len(t, got, quarantineBatchMaxIDs)
	})

	t.Run("duplicates collapse and whitespace is trimmed", func(t *testing.T) {
		id := uuid.NewString()
		got, err := bind(t, `{"ids":[" `+id+` ","`+id+`"]}`)
		require.NoError(t, err)
		require.Equal(t, []string{id}, got, "one row must be reported once")
	})

	t.Run("ids are canonicalised", func(t *testing.T) {
		id := uuid.NewString()
		got, err := bind(t, `{"ids":["`+strings.ToUpper(id)+`"]}`)
		require.NoError(t, err)
		require.Equal(t, []string{id}, got)
	})
}
