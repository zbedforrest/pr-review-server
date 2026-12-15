package llm

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"pr-review-server/pkg/depwatch"
)

// apiError is a failed OpenRouter response with the HTTP status it carried,
// or 0 for a failure reported inside a 200 body without a numeric code.
type apiError struct {
	status int
	msg    string
}

func (e *apiError) Error() string { return e.msg }

// bodyError turns an error object in a 200 body into an apiError, reading the
// provider's status from its code when it is numeric.
func bodyError(e *openRouterError) *apiError {
	status, _ := strconv.Atoi(strings.Trim(string(e.Code), `"`))
	return &apiError{status: status, msg: "OpenRouter API error: " + e.Message}
}

// recordOpenRouter counts one finished OpenRouter request under dep. A
// request the caller cancelled is not counted.
func recordOpenRouter(dep, op string, started time.Time, err error) {
	if dep == "" {
		return
	}
	if err == nil {
		depwatch.Record(dep, op, true, "", time.Since(started))
		return
	}
	var api *apiError
	if errors.As(err, &api) {
		code := "provider_error"
		if api.status >= 400 {
			if _, code = depwatch.HTTPCode(api.status); code == "" {
				code = depwatch.CodeHTTP4xx
			}
		}
		depwatch.Record(dep, op, false, code, time.Since(started))
		return
	}
	if code, counted := depwatch.ErrCode(err); counted {
		if code == depwatch.CodeOther {
			code = "bad_response"
		}
		depwatch.Record(dep, op, false, code, time.Since(started))
	}
}

// recordGemini counts one finished Gemini request. The two SDKs in use share
// no error type, so the code is read from the error text.
func recordGemini(op string, started time.Time, err error) {
	if err == nil {
		depwatch.Record(depwatch.Gemini, op, true, "", time.Since(started))
		return
	}
	if errors.Is(err, context.Canceled) {
		return
	}
	text := err.Error()
	has := func(parts ...string) bool {
		for _, p := range parts {
			if strings.Contains(text, p) {
				return true
			}
		}
		return false
	}
	code := depwatch.CodeOther
	switch {
	case errors.Is(err, context.DeadlineExceeded), has("DeadlineExceeded", "DEADLINE_EXCEEDED"):
		code = depwatch.CodeTimeout
	case has("429", "RESOURCE_EXHAUSTED", "ResourceExhausted"):
		code = depwatch.CodeHTTP429
	case has("500", "502", "503", "504", "UNAVAILABLE", "Unavailable", "INTERNAL"):
		code = depwatch.CodeHTTP5xx
	case has("401", "403", "API key"):
		code = depwatch.CodeHTTP4xx
	case has("no response from AI", "unexpected response format"):
		code = "empty_response"
	}
	depwatch.Record(depwatch.Gemini, op, false, code, time.Since(started))
}
