// 通过授权状态 HTTP 入口回放 115 长轮询响应，覆盖正文解析和会话状态更新。
package handler

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"film-fusion/app/config"
	"film-fusion/app/logger"

	sdk115 "github.com/OpenListTeam/115-sdk-go"
	"github.com/gin-gonic/gin"
)

func Test115QRCodeStatusPolling(t *testing.T) {
	h := NewAuth115Handler(nil, logger.New(config.LogConfig{Output: "stdout"}))
	router := gin.New()
	router.POST("/status", func(c *gin.Context) {
		c.Set("user_id", uint(7))
		h.CheckStatus(c)
	})

	const idle = `{"state":1,"code":0,"message":"","data":{}}`
	statusBody := func(status int) string {
		return fmt.Sprintf(`{"state":1,"code":0,"data":{"msg":"ok","status":%d}}`, status)
	}
	for _, tc := range []struct {
		name        string
		before      int
		upstream    int
		contentType string
		body        string
		wantHTTP    int
		wantStatus  int
	}{
		{"idle", 0, 200, "text/plain; charset=utf-8", idle, 200, 0},
		{"waiting", 0, 200, "text/plain", statusBody(0), 200, 0},
		{"scanned", 0, 200, "text/plain; charset=utf-8", statusBody(1), 200, 1},
		{"idle after scan", 1, 200, "text/plain", idle, 200, 1},
		{"late waiting", 1, 200, "text/plain", statusBody(0), 200, 1},
		{"confirmed", 1, 200, "text/plain; charset=utf-8", statusBody(2), 200, 2},
		{"confirmed directly", 0, 200, "application/json", statusBody(2), 200, 2},
		{"late scan", 2, 200, "text/plain", statusBody(1), 200, 2},
		{"expired", 0, 200, "text/plain", statusBody(-1), 200, -1},
		{"cancelled", 1, 200, "text/plain", statusBody(-2), 200, -2},
		{"upstream HTTP error", 1, 503, "text/plain", statusBody(2), 502, 1},
		{"provider rejected", 1, 200, "text/plain", `{"state":0,"code":1,"data":{"status":2}}`, 502, 1},
		{"missing data", 0, 200, "text/plain", `{"state":1,"code":0}`, 502, 0},
		{"missing status", 0, 200, "text/plain", `{"state":1,"data":{"msg":"ok"}}`, 502, 0},
		{"null status", 0, 200, "text/plain", `{"state":1,"data":{"status":null}}`, 502, 0},
		{"unknown status", 1, 200, "text/plain", statusBody(99), 502, 1},
		{"invalid JSON", 1, 200, "text/html", "<html>", 502, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const id = "test-qr-status"
			session := &authSession{
				UserID:     7,
				CreatedAt:  time.Now(),
				lastStatus: tc.before,
				DeviceCode: &sdk115.AuthDeviceCodeResp{UID: "test-uid", Time: 123, Sign: "a+b/c="},
			}
			authSessionsMu.Lock()
			authSessions[id] = session
			authSessionsMu.Unlock()
			t.Cleanup(func() {
				authSessionsMu.Lock()
				delete(authSessions, id)
				authSessionsMu.Unlock()
			})
			h.statusClient.Transport = scoped115Transport(func(r *http.Request) (*http.Response, error) {
				q := r.URL.Query()
				if r.Method != http.MethodGet || r.URL.Host != "qrcodeapi.115.com" || r.URL.Path != "/get/status/" ||
					q.Get("uid") != "test-uid" || q.Get("time") != "123" || q.Get("sign") != "a+b/c=" {
					t.Fatal("unexpected upstream status request")
				}
				return &http.Response{
					StatusCode: tc.upstream,
					Header:     http.Header{"Content-Type": {tc.contentType}},
					Body:       io.NopCloser(strings.NewReader(tc.body)),
					Request:    r,
				}, nil
			})

			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/status", strings.NewReader(`{"session_id":"`+id+`"}`)))
			var response struct {
				Code int
				Data *struct{ Status *int }
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil || rec.Code != tc.wantHTTP {
				t.Fatalf("HTTP %d, body %s", rec.Code, rec.Body)
			}
			if tc.wantHTTP == 200 {
				if response.Code != 0 || response.Data == nil || response.Data.Status == nil || *response.Data.Status != tc.wantStatus {
					t.Errorf("unexpected status response %s", rec.Body)
				}
			} else if response.Code != tc.wantHTTP || response.Data != nil {
				t.Errorf("unexpected error response %s", rec.Body)
			}

			authSessionsMu.Lock()
			defer authSessionsMu.Unlock()
			if session.lastStatus != tc.wantStatus || (authSessions[id] == nil) != (tc.wantStatus == -2) {
				t.Error("unexpected session state after poll")
			}
		})
	}
}
