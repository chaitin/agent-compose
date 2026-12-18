package proxy

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/labstack/echo/v4"
	"google.golang.org/grpc/codes"
)

// EchoHTTPErrorHandler formats Echo HTTP errors with the daemon's standard
// {"err": ..., "msg": ...} JSON envelope.
func EchoHTTPErrorHandler(err error, c echo.Context) {
	if c.Response().Committed {
		return
	}

	var he *echo.HTTPError
	if errors.As(err, &he) {
		if he.Internal != nil {
			var internal *echo.HTTPError
			if errors.As(he.Internal, &internal) {
				he = internal
			}
		}
	} else {
		he = &echo.HTTPError{
			Code:    http.StatusInternalServerError,
			Message: http.StatusText(http.StatusInternalServerError),
		}
	}

	code := he.Code
	msg := he.Message
	switch m := he.Message.(type) {
	case string:
		msg = fmt.Sprintf("%s, %s", m, err.Error())
	case json.Marshaler:
		// Keep custom marshaler payload intact.
	case error:
		msg = m.Error()
	}

	if c.Request().Method == http.MethodHead {
		err = c.NoContent(he.Code)
	} else {
		errType := codes.Internal.String()
		if code < http.StatusInternalServerError {
			errType = codes.Unknown.String()
		}
		err = c.JSON(code, echo.Map{
			"err": &errType,
			"msg": msg,
		})
	}
	if err != nil {
		slog.Error("http error in error", "err", err)
	}
}
