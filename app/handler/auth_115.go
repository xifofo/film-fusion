// 115 扫码会话与状态读取；凭据交换和资料保存见 auth_115_account.go。
package handler

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"film-fusion/app/config"
	"film-fusion/app/database"
	"film-fusion/app/logger"

	sdk115 "github.com/OpenListTeam/115-sdk-go"
	"github.com/gin-gonic/gin"
)

// Auth115Handler 115授权处理器
type Auth115Handler struct {
	config       *config.Config
	logger       *logger.Logger
	statusClient http.Client
}

// NewAuth115Handler 创建115授权处理器
func NewAuth115Handler(cfg *config.Config, log *logger.Logger) *Auth115Handler {
	return &Auth115Handler{
		config: cfg,
		logger: log,
		// 115 在没有状态变化时会长轮询约 30 秒，给响应传输留出余量。
		statusClient: http.Client{Timeout: 45 * time.Second},
	}
}

// Auth115QrCodeRequest 获取二维码请求
type Auth115QrCodeRequest struct {
	ClientID string `json:"client_id" binding:"required"`
	Name     string `json:"name"` // 兼容旧客户端；新建名称由授权账户资料生成
}

// Auth115StatusRequest 查询授权状态请求
type Auth115StatusRequest struct {
	SessionID string `json:"session_id" binding:"required"`
}

// Auth115CompleteRequest 完成授权请求
type Auth115CompleteRequest struct {
	StorageID uint   `json:"storage_id"` // 云存储配置ID，用于重新登录场景指定更新目标
	SessionID string `json:"session_id" binding:"required"`
}

// ApiResponse 统一的API响应格式
type ApiResponse struct {
	Code    int    `json:"code"`    // 状态码，0表示成功
	Message string `json:"message"` // 响应消息
	Data    any    `json:"data"`    // 响应数据
}

// 创建成功响应
func (h *Auth115Handler) success(c *gin.Context, data any, message string) {
	c.JSON(http.StatusOK, ApiResponse{
		Code:    0,
		Message: message,
		Data:    data,
	})
}

// 创建错误响应
func (h *Auth115Handler) error(c *gin.Context, statusCode int, errorCode int, message string) {
	c.JSON(statusCode, ApiResponse{
		Code:    errorCode,
		Message: message,
		Data:    nil,
	})
}

// generateLoginCodeVerifier 生成 PKCE verifier，长度按协议限定为 43–128 个 URL 安全字符。
func generateLoginCodeVerifier(length int) (string, error) {
	length = min(128, max(43, length))
	bytes := make([]byte, (length*3+3)/4)
	if _, err := rand.Read(bytes); err != nil {
		return "", err
	}

	return base64.RawURLEncoding.EncodeToString(bytes)[:length], nil
}

const authSessionTTL = 15 * time.Minute

// 存储会话信息
var (
	authSessions   = make(map[string]*authSession)
	authSessionsMu sync.Mutex
)

type authSession struct {
	// 最近收到的扫码状态，由 authSessionsMu 保护；空轮询沿用此值。
	lastStatus   int
	DeviceCode   *sdk115.AuthDeviceCodeResp
	CodeVerifier string
	ClientID     string
	Name         string
	UserID       uint
	CreatedAt    time.Time
}

// GetQrCode 获取115登录二维码
func (h *Auth115Handler) GetQrCode(c *gin.Context) {
	var req Auth115QrCodeRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		h.error(c, http.StatusBadRequest, 400, "请求参数错误")
		return
	}
	req.ClientID = strings.TrimSpace(req.ClientID)
	req.Name = strings.TrimSpace(req.Name)
	if !database.Valid115ClientID(req.ClientID) {
		h.error(c, http.StatusBadRequest, 400, "请填写有效的应用 ID")
		return
	}

	// 获取当前用户ID
	userID := c.GetUint("user_id")
	if userID == 0 {
		h.error(c, http.StatusUnauthorized, 401, "用户未认证")
		return
	}

	// 生成随机 code verifier
	codeVerifier, err := generateLoginCodeVerifier(43)
	if err != nil {
		h.logger.Errorf("生成 code verifier 错误: %v", err)
		h.error(c, http.StatusInternalServerError, 500, "生成授权码失败")
		return
	}

	// 创建115 SDK客户端
	sdk115Client := sdk115.New()

	// 获取设备码
	ctx, cancel := context.WithTimeout(c.Request.Context(), 30*time.Second)
	defer cancel()
	deviceCode, err := sdk115Client.AuthDeviceCode(ctx, req.ClientID, codeVerifier)
	if err != nil {
		h.logger.Errorf("获取 115 设备码错误: %v", err)
		h.error(c, http.StatusInternalServerError, 500, "获取设备码失败")
		return
	}

	// 生成会话ID
	sessionID := fmt.Sprintf("%d_%d", userID, time.Now().UnixNano())

	// 保存会话信息
	authSessionsMu.Lock()
	authSessions[sessionID] = &authSession{
		DeviceCode:   deviceCode,
		CodeVerifier: codeVerifier,
		ClientID:     req.ClientID,
		Name:         req.Name,
		UserID:       userID,
		CreatedAt:    time.Now(),
	}
	authSessionsMu.Unlock()

	// 清理过期会话（15分钟）
	h.cleanExpiredSessions()

	h.success(c, gin.H{
		"qr_code_data": deviceCode.QrCode,
		"session_id":   sessionID,
	}, "请使用115手机客户端扫描二维码")
}

var qrStatusMessages = map[int]string{
	-2: "已取消登录",
	-1: "二维码已过期",
	0:  "等待扫码",
	1:  "扫码成功，等待确认",
	2:  "确认登录成功",
}

// fetchQRStatus 直接读取 115 的 JSON 正文，兼容 text/plain 响应头。成功的空轮询返回 nil。
func (h *Auth115Handler) fetchQRStatus(ctx context.Context, device *sdk115.AuthDeviceCodeResp) (*int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, sdk115.ApiQrCodeStatus, nil)
	if err != nil {
		return nil, err
	}
	query := req.URL.Query()
	query.Set("uid", device.UID)
	query.Set("time", strconv.FormatInt(device.Time, 10))
	query.Set("sign", device.Sign)
	req.URL.RawQuery = query.Encode()

	resp, err := h.statusClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// HTTP 错误可能携带含签名的完整请求 URL。
		return nil, errors.New("115 扫码状态请求失败")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("115 扫码状态接口返回 HTTP %d", resp.StatusCode)
	}

	const maxBody = 64 << 10
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil || len(raw) > maxBody {
		return nil, errors.New("无法读取 115 扫码状态响应")
	}
	var result sdk115.AuthResp[map[string]json.RawMessage]
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, errors.New("115 扫码状态响应格式错误")
	}
	if result.State != 1 || result.Code != 0 || result.Errno != 0 || result.Error != "" || result.Data == nil {
		return nil, fmt.Errorf("115 扫码状态无效 (state=%d, code=%d, errno=%d)", result.State, result.Code, result.Errno)
	}
	if len(result.Data) == 0 {
		return nil, nil
	}
	var status *int
	if err := json.Unmarshal(result.Data["status"], &status); err != nil || status == nil {
		return nil, errors.New("115 扫码状态缺失或格式错误")
	}
	if _, ok := qrStatusMessages[*status]; !ok {
		return nil, fmt.Errorf("未知的 115 扫码状态 %d", *status)
	}
	return status, nil
}

// CheckStatus 检查授权状态
func (h *Auth115Handler) CheckStatus(c *gin.Context) {
	var req Auth115StatusRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		h.error(c, http.StatusBadRequest, 400, "请求参数错误")
		return
	}

	session, ok := h.loadAuthSession(c, req.SessionID)
	if !ok {
		return
	}

	reported, err := h.fetchQRStatus(c.Request.Context(), session.DeviceCode)
	if err != nil {
		h.logger.Errorf("查询二维码状态失败: %v", err)
		h.error(c, http.StatusBadGateway, 502, "查询授权状态失败")
		return
	}

	// 并发轮询可能乱序返回。空响应或较早的等待状态都不能覆盖已扫码或终态。
	authSessionsMu.Lock()
	if reported != nil && (session.lastStatus == 0 || session.lastStatus == 1 && *reported != 0) {
		session.lastStatus = *reported
	}
	status := session.lastStatus
	if status == -2 {
		delete(authSessions, req.SessionID)
	}
	authSessionsMu.Unlock()

	h.success(c, gin.H{"status": status}, qrStatusMessages[status])
}

// loadAuthSession 所有授权入口共用身份和有效期检查，不允许跨用户轮询或交换凭据。
func (h *Auth115Handler) loadAuthSession(c *gin.Context, id string) (*authSession, bool) {
	userID := c.GetUint("user_id")
	if userID == 0 {
		h.error(c, http.StatusUnauthorized, 401, "用户未认证")
		return nil, false
	}

	authSessionsMu.Lock()
	defer authSessionsMu.Unlock()
	session, exists := authSessions[id]
	switch {
	case !exists:
		h.error(c, http.StatusNotFound, 404, "会话不存在或已过期")
	case session.UserID != userID:
		h.error(c, http.StatusForbidden, 403, "无权访问此会话")
	case time.Since(session.CreatedAt) > authSessionTTL:
		delete(authSessions, id)
		h.error(c, http.StatusGone, 410, "会话已过期")
	default:
		return session, true
	}

	return nil, false
}

// cleanExpiredSessions 清理过期会话
func (h *Auth115Handler) cleanExpiredSessions() {
	now := time.Now()
	authSessionsMu.Lock()
	defer authSessionsMu.Unlock()
	for sessionID, session := range authSessions {
		if now.Sub(session.CreatedAt) > authSessionTTL {
			delete(authSessions, sessionID)
		}
	}
}

// GetAuthSessions 获取当前用户的活跃授权会话（用于调试）
func (h *Auth115Handler) GetAuthSessions(c *gin.Context) {
	userID := c.GetUint("user_id")
	if userID == 0 {
		h.error(c, http.StatusUnauthorized, 401, "用户未认证")
		return
	}

	h.cleanExpiredSessions()

	var sessions []gin.H
	authSessionsMu.Lock()
	for sessionID, session := range authSessions {
		if session.UserID == userID {
			sessions = append(sessions, gin.H{
				"session_id": sessionID,
				"name":       session.Name,
				"client_id":  session.ClientID,
				"created_at": session.CreatedAt,
				"expires_at": session.CreatedAt.Add(authSessionTTL),
			})
		}
	}
	authSessionsMu.Unlock()

	h.success(c, gin.H{
		"sessions": sessions,
		"count":    len(sessions),
	}, "获取会话列表成功")
}
