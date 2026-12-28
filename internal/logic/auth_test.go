package logic

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/MirrorChyan/resource-backend/internal/pkg/errs"
)

// Only an explicit code 0 with status 200 passes; a code above 0 refuses whatever the status.
func TestCallAuth(t *testing.T) {
	l := &VersionLogic{logger: zap.NewNop()}
	for _, c := range []struct {
		status  int
		body    string
		passes  bool
		refused bool
	}{
		{200, `{"code":0,"msg":"success","data":1900000000}`, true, false},
		{200, `{"code":0,"msg":"success","data":null}`, true, false},
		{200, `{"code":7001,"msg":"invalid"}`, false, true},
		{400, `{"code":1,"msg":"refused"}`, false, true},
		{500, `{"code":-1,"msg":"unexpected"}`, false, false},
		{500, `{"code":0}`, false, false},
		{404, `{"error_msg":"404 Route Not Found"}`, false, false},
		{200, `{}`, false, false},
		{200, `{"code":null}`, false, false},
		{200, `null`, false, false},
		{200, ``, false, false},
		{502, `<html></html>`, false, false},
	} {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(c.status)
			_, _ = w.Write([]byte(c.body))
		}))
		_, err := l.callAuth(s.URL, struct{}{})
		s.Close()
		if c.passes {
			require.NoError(t, err, c.body)
			continue
		}
		require.Error(t, err, c.body)
		var biz *errs.Error
		if c.refused {
			require.ErrorAs(t, err, &biz, c.body)
		} else {
			require.NotErrorAs(t, err, &biz, c.body)
		}
	}
}
