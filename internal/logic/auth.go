package logic

import (
	"errors"
	"fmt"
	"time"

	"github.com/bytedance/sonic"
	"github.com/gofiber/fiber/v3"
	"github.com/valyala/fasthttp"
	"go.uber.org/zap"

	. "github.com/MirrorChyan/resource-backend/internal/model"
	"github.com/MirrorChyan/resource-backend/internal/pkg/errs"
)

// authTimeout bounds a call to a validation service, the dial included. It is generous, as
// the service may still count a download whose call timed out.
const authTimeout = 10 * time.Second

// authClient is apart from the shared client of fasthttp, whose connections others may
// keep alive. Calls beyond the bound fail at once.
var authClient = &fasthttp.Client{MaxConnsPerHost: 512}

// errValidationFailed is an answer that neither passes nor refuses.
var errValidationFailed = errors.New("validation failed")

// callAuth posts req to a validation service and returns the data of its answer. Only an
// explicit code 0 with status 200 passes. A refusal, a code above 0, is an errs.Error
// whatever its status, as the service sends some with a status of their own.
func (l *VersionLogic) callAuth(url string, req any) (int64, error) {
	body, err := sonic.Marshal(req)
	if err != nil {
		return 0, err
	}

	request, resp := fasthttp.AcquireRequest(), fasthttp.AcquireResponse()
	defer func() {
		fasthttp.ReleaseRequest(request)
		fasthttp.ReleaseResponse(resp)
	}()
	request.SetRequestURI(url)
	request.Header.SetMethod(fiber.MethodPost)
	request.Header.SetContentType(fiber.MIMEApplicationJSON)
	request.SetBody(body)
	// a POST is not retried on a stale keep-alive connection
	request.SetConnectionClose()

	if err := authClient.DoTimeout(request, resp, authTimeout); err != nil {
		l.logger.Error("Failed to request validation", zap.Error(err))
		return 0, err
	}

	var (
		result ValidateResponse
		status = resp.StatusCode()
	)
	if err := sonic.Unmarshal(resp.Body(), &result); err != nil {
		l.logger.Error("Failed to decode validation response",
			zap.Int("status code", status),
			zap.Error(err),
		)
		return 0, err
	}

	switch code := result.Code; {
	case code != nil && *code > 0:
		l.logger.Info("validation refused",
			zap.Int("code", *code),
			zap.String("msg", result.Msg),
		)
		return 0, errs.New(*code, fiber.StatusForbidden, result.Msg, nil)
	case code == nil || *code < 0 || status != fiber.StatusOK:
		l.logger.Error("validation failed",
			zap.Int("status code", status),
			zap.Intp("code", code),
			zap.String("msg", result.Msg),
		)
		return 0, fmt.Errorf("validation service answered %d: %w", status, errValidationFailed)
	}
	return result.Data, nil
}
