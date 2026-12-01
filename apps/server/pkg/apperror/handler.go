package apperror

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/labstack/echo/v5"
)

// pgError extracts a *pgconn.PgError from anywhere in the error chain.
// Returns nil if err is not (or does not wrap) a Postgres error.
func pgError(err error) *pgconn.PgError {
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok {
		return pgErr
	}
	return nil
}

// pgErrorMessage builds a human-readable message from a PgError using the
// constraint name, table, and column when available.
func pgErrorMessage(pgErr *pgconn.PgError) string {
	switch pgErr.Code {
	case "23505": // unique_violation
		if pgErr.ConstraintName != "" {
			return fmt.Sprintf("duplicate value violates unique constraint %q", pgErr.ConstraintName)
		}
		return "a record with that value already exists"
	case "23503": // foreign_key_violation
		if pgErr.ConstraintName != "" {
			return fmt.Sprintf("foreign key constraint %q violated — referenced record does not exist", pgErr.ConstraintName)
		}
		return "referenced record does not exist"
	case "23502": // not_null_violation
		if pgErr.ColumnName != "" {
			return fmt.Sprintf("column %q must not be null", pgErr.ColumnName)
		}
		return "a required field is missing"
	case "23514": // check_violation
		if pgErr.ConstraintName != "" {
			return fmt.Sprintf("value violates check constraint %q", pgErr.ConstraintName)
		}
		return "a field value failed a database check constraint"
	}
	return pgErr.Message
}

// HTTPErrorHandler returns an Echo error handler that formats errors in a standard JSON format.
// This is the canonical error handler used by both production and test servers.
func HTTPErrorHandler(log *slog.Logger) echo.HTTPErrorHandler {
	return func(c *echo.Context, err error) {
		if r, _ := echo.UnwrapResponse(c.Response()); r != nil && r.Committed {
			return
		}

		// Default error response
		code := http.StatusInternalServerError
		errorObj := map[string]any{
			"code":    "internal_error",
			"message": "An internal error occurred",
		}

		// Handle our custom app errors first (errors.As unwraps fmt.Errorf chains)
		if appErr, ok := errors.AsType[*Error](err); ok {
			code = appErr.HTTPStatus
			errorObj["code"] = appErr.Code
			errorObj["message"] = appErr.Message
			if len(appErr.Details) > 0 {
				errorObj["details"] = appErr.Details
			}
		} else if pgErr := pgError(err); pgErr != nil {
			// Map Postgres error codes to HTTP status codes so DB constraint
			// violations never surface as opaque 500s.
			msg := pgErrorMessage(pgErr)
			switch pgErr.Code {
			case "23505": // unique_violation
				code = http.StatusConflict
				errorObj["code"] = "conflict"
				errorObj["message"] = msg
			case "23503": // foreign_key_violation
				code = http.StatusConflict
				errorObj["code"] = "conflict"
				errorObj["message"] = msg
			case "23502": // not_null_violation
				code = http.StatusBadRequest
				errorObj["code"] = "bad_request"
				errorObj["message"] = msg
			case "23514": // check_violation
				code = http.StatusBadRequest
				errorObj["code"] = "bad_request"
				errorObj["message"] = msg
			default:
				// Unknown Postgres error — stays 500, logged with pg code for diagnosis
				log.Error("unhandled postgres error",
					slog.String("pg_code", pgErr.Code),
					slog.String("pg_message", pgErr.Message),
					slog.String("constraint", pgErr.ConstraintName),
					slog.String("table", pgErr.TableName),
				)
			}
		} else if structured, ok := errors.AsType[*StructuredHTTPError](err); ok {
			// Structured bodies (ToEchoError, the auth middleware) carry the
			// whole envelope under "error"; copy its fields verbatim.
			code = structured.HTTPStatus
			if errInner, ok := structured.Body["error"].(map[string]any); ok {
				for k, v := range errInner {
					errorObj[k] = v
				}
			}
		} else if status := echo.StatusCode(err); status != 0 {
			// Plain echo HTTP errors, and in v5 the predefined errors too:
			// echo.ErrNotFound &c. are sentinels implementing HTTPStatusCoder,
			// not *echo.HTTPError, so echo.StatusCode is the only check that
			// matches both.
			code = status
			msg := http.StatusText(code)
			if he, ok := errors.AsType[*echo.HTTPError](err); ok && he.Message != "" {
				msg = he.Message
			}
			errorObj["message"] = msg
			// Map HTTP status to error code
			switch code {
			case http.StatusUnauthorized:
				errorObj["code"] = "unauthorized"
			case http.StatusForbidden:
				errorObj["code"] = "forbidden"
			case http.StatusNotFound:
				errorObj["code"] = "not_found"
			case http.StatusBadRequest:
				errorObj["code"] = "bad_request"
			case http.StatusConflict:
				errorObj["code"] = "conflict"
			case http.StatusUnprocessableEntity:
				errorObj["code"] = "validation_error"
			}
		}

		// Log error (5xx errors get logged at error level)
		if code >= 500 {
			log.Error("request error",
				slog.Int("status", code),
				slog.String("error", err.Error()),
			)
		}

		// Format standard JSON error response
		response := map[string]any{
			"error": errorObj,
		}

		// Send error response
		// This is the error path's own write: it is what commits the status, and
		// there is no handler left to report a failure to.
		if c.Request().Method == http.MethodHead {
			_ = c.NoContent(code)
		} else {
			_ = c.JSON(code, response)
		}
	}
}
