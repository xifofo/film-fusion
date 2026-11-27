package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"film-fusion/app/logger"

	sdk115 "github.com/OpenListTeam/115-sdk-go"
	driver "github.com/SheltonZhu/115driver/pkg/driver"
	"github.com/go-resty/resty/v2"
)

type Web115Service struct {
	logger     *logger.Logger
	httpClient *http.Client
}

func (s *Web115Service) newOpenAPIClient(accessToken string) *sdk115.Client {
	client := sdk115.New(sdk115.WithAccessToken(strings.TrimSpace(accessToken)))
	if s.httpClient != nil {
		client.SetHttpClient(s.httpClient)
	} else {
		client.SetHttpClient(&http.Client{Timeout: 30 * time.Second})
	}
	return client
}

type Web115File struct {
	FileID     string `json:"file_id"`
	ParentID   string `json:"parent_id,omitempty"`
	Name       string `json:"name"`
	PickCode   string `json:"pick_code"`
	SHA1       string `json:"sha1"`
	IsFile     bool   `json:"is_file"`
	Size       int64  `json:"size"`
	UploadedAt int64  `json:"uploaded_at,omitempty"`
	UpdatedAt  int64  `json:"updated_at,omitempty"`
	Complete   bool   `json:"complete"`
}

type Web115ListResult struct {
	Items []Web115File
	Total int64
	Raw   []byte
}

type Web115SupervisionInfo struct {
	FileID    string
	Name      string
	PickCode  string
	SHA1      string
	Size      int64
	IsCollect bool
	FileType  int
}

func NewWeb115Service(log *logger.Logger) *Web115Service {
	return &Web115Service{
		logger: log,
	}
}

func (s *Web115Service) GetFiles(cookie, cid string, offset, limit int) (Web115ListResult, error) {
	cookie = normalizeCookie(cookie)
	if cookie == "" {
		return Web115ListResult{}, fmt.Errorf("115 Cookie 为空")
	}

	client, err := s.NewClient(cookie)
	if err != nil {
		return Web115ListResult{}, err
	}

	return s.GetFilesWithClient(client, cid, offset, limit)
}

func (s *Web115Service) GetFilesWithClient(client *driver.Pan115Client, cid string, offset, limit int) (Web115ListResult, error) {
	if limit <= 0 || limit > int(driver.MaxDirPageLimit) {
		limit = int(driver.MaxDirPageLimit)
	}

	req := client.NewRequest().ForceContentType("application/json;charset=UTF-8")
	params := map[string]string{
		"aid":           "1",
		"cid":           cid,
		"offset":        strconv.Itoa(offset),
		"limit":         strconv.Itoa(limit),
		"type":          "0",
		"show_dir":      "0",
		"fc_mix":        "0",
		"natsort":       "1",
		"count_folders": "1",
		"format":        "json",
		"custom_order":  "0",
	}

	result := driver.FileListResp{}
	req.SetQueryParams(params).SetResult(&result)
	resp, err := req.Get(driver.ApiFileList)
	if err = driver.CheckErr(err, &result, resp); err != nil {
		raw := ""
		if resp != nil {
			raw = resp.String()
		}
		s.logger.Errorf("115 GetFiles 失败 cid=%s offset=%d limit=%d err=%v raw=%s", cid, offset, limit, err, raw)
		return Web115ListResult{}, err
	}

	items := make([]Web115File, 0, len(result.Files))
	for _, fileInfo := range result.Files {
		file := (&driver.File{}).From(&fileInfo)
		items = append(items, Web115File{
			FileID:   file.FileID,
			Name:     file.Name,
			PickCode: file.PickCode,
			SHA1:     file.Sha1,
			IsFile:   !file.IsDirectory,
			Size:     file.Size,
			Complete: true,
		})
	}

	return Web115ListResult{
		Items: items,
		Total: int64(result.Count),
		Raw:   []byte(resp.String()),
	}, nil
}

// ResolveFilePathWithClient 仅使用 Cookie 会话，将 115 完整文件路径解析为文件信息。
// 先通过父目录路径取得 CID，再分页列出该目录的文件并精确匹配文件名，避免全盘搜索的重名歧义。
func (s *Web115Service) ResolveFilePathWithClient(client *driver.Pan115Client, filePath string) (Web115File, bool, error) {
	if client == nil {
		return Web115File{}, false, fmt.Errorf("115 client 为空")
	}
	return resolveWeb115FilePath(
		filePath,
		func(dir string) (string, bool, error) {
			return s.ResolveDirPathWithClient(client, dir)
		},
		func(cid string, offset, limit int) (Web115ListResult, error) {
			return s.GetFilesWithClient(client, cid, offset, limit)
		},
	)
}

// ResolveFilePathWithOpenAPI uses the 115 OpenAPI path lookup and returns the
// same neutral file shape as the Cookie resolver.
func (s *Web115Service) ResolveFilePathWithOpenAPI(ctx context.Context, accessToken, filePath string) (Web115File, bool, error) {
	accessToken = strings.TrimSpace(accessToken)
	if accessToken == "" {
		return Web115File{}, false, fmt.Errorf("115 OpenAPI AccessToken 为空")
	}
	filePath = strings.TrimSpace(filePath)
	if decoded, err := url.PathUnescape(filePath); err == nil {
		filePath = decoded
	}
	normalizedPath := path.Clean("/" + strings.TrimPrefix(filePath, "/"))
	client := s.newOpenAPIClient(accessToken)
	info, err := client.GetFolderInfoByPath(ctx, normalizedPath)
	if err != nil {
		return Web115File{}, false, err
	}
	// size 是展示文本，秒传必须优先使用 size_byte 的精确字节数。
	// 兼容仅返回整数字节数的旧响应；缺失时由秒传入口补齐并校验。
	size := info.SizeByte
	if size <= 0 {
		var sizeErr error
		size, sizeErr = strconv.ParseInt(strings.TrimSpace(info.Size), 10, 64)
		if sizeErr != nil || size < 0 {
			size = 0
		}
	}
	fileName := strings.TrimSpace(info.FileName)
	if fileName == "" {
		fileName = path.Base(normalizedPath)
	}
	return Web115File{
		FileID:   strings.TrimSpace(info.FileID),
		Name:     fileName,
		PickCode: strings.TrimSpace(info.PickCode),
		SHA1:     strings.TrimSpace(info.Sha1),
		IsFile:   true,
		Size:     size,
	}, true, nil
}

func resolveWeb115FilePath(
	filePath string,
	resolveDir func(string) (string, bool, error),
	listFiles func(string, int, int) (Web115ListResult, error),
) (Web115File, bool, error) {
	filePath = strings.TrimSpace(filePath)
	if decoded, err := url.PathUnescape(filePath); err == nil {
		filePath = decoded
	}
	filePath = path.Clean("/" + strings.TrimPrefix(filePath, "/"))
	fileName := path.Base(filePath)
	if filePath == "/" || fileName == "." || fileName == ".." || strings.TrimSpace(fileName) == "" {
		return Web115File{}, false, fmt.Errorf("115 文件路径无效: %q", filePath)
	}

	parentPath := path.Dir(filePath)
	parentID, found, err := resolveDir(parentPath)
	if err != nil {
		return Web115File{}, false, fmt.Errorf("解析 115 父目录失败 path=%q: %w", parentPath, err)
	}
	if !found || strings.TrimSpace(parentID) == "" {
		return Web115File{}, false, nil
	}

	limit := int(driver.MaxDirPageLimit)
	for offset := 0; ; offset += limit {
		list, err := listFiles(parentID, offset, limit)
		if err != nil {
			return Web115File{}, false, fmt.Errorf("查询 115 父目录文件失败 cid=%s offset=%d: %w", parentID, offset, err)
		}
		for _, item := range list.Items {
			if item.IsFile && item.Name == fileName {
				return item, true, nil
			}
		}

		if list.Total > 0 {
			if int64(offset+limit) >= list.Total {
				break
			}
		} else if len(list.Items) < limit {
			break
		}
		if len(list.Items) == 0 {
			break
		}
	}
	return Web115File{}, false, nil
}

func (s *Web115Service) GetDirectories(cookie, cid string, offset, limit int) (Web115ListResult, error) {
	cookie = normalizeCookie(cookie)
	if cookie == "" {
		return Web115ListResult{}, fmt.Errorf("115 Cookie 为空")
	}

	client, err := s.NewClient(cookie)
	if err != nil {
		return Web115ListResult{}, err
	}

	return s.GetDirectoriesWithClient(client, cid, offset, limit)
}

func (s *Web115Service) GetDirectoriesWithClient(client *driver.Pan115Client, cid string, offset, limit int) (Web115ListResult, error) {
	if limit <= 0 || limit > int(driver.MaxDirPageLimit) {
		limit = int(driver.MaxDirPageLimit)
	}

	req := client.NewRequest().ForceContentType("application/json;charset=UTF-8")
	params := map[string]string{
		"aid":           "1",
		"cid":           cid,
		"offset":        strconv.Itoa(offset),
		"limit":         strconv.Itoa(limit),
		"type":          "0",
		"nf":            "1",
		"fc_mix":        "0",
		"natsort":       "1",
		"count_folders": "1",
		"format":        "json",
		"custom_order":  "0",
	}

	result := driver.FileListResp{}
	req.SetQueryParams(params).SetResult(&result)
	resp, err := req.Get(driver.ApiFileList)
	if err = driver.CheckErr(err, &result, resp); err != nil {
		raw := ""
		if resp != nil {
			raw = resp.String()
		}
		s.logger.Errorf("115 GetDirectories 失败 cid=%s offset=%d limit=%d err=%v raw=%s", cid, offset, limit, err, raw)
		return Web115ListResult{}, err
	}

	items := make([]Web115File, 0, len(result.Files))
	for _, fileInfo := range result.Files {
		file := (&driver.File{}).From(&fileInfo)
		if !file.IsDirectory {
			continue
		}
		items = append(items, Web115File{
			FileID:   file.FileID,
			Name:     file.Name,
			PickCode: file.PickCode,
			SHA1:     file.Sha1,
			IsFile:   false,
			Size:     file.Size,
			Complete: true,
		})
	}

	return Web115ListResult{
		Items: items,
		Total: int64(result.Count),
		Raw:   []byte(resp.String()),
	}, nil
}

// GetDirectoriesWithOpenAPI 使用目标账号 AccessToken 查询子目录，
// 作为 Cookie WebAPI 被风控或临时不可用时的回退。
func (s *Web115Service) GetDirectoriesWithOpenAPI(ctx context.Context, accessToken, cid string, offset, limit int) (Web115ListResult, error) {
	accessToken = strings.TrimSpace(accessToken)
	if accessToken == "" {
		return Web115ListResult{}, fmt.Errorf("115 OpenAPI AccessToken 为空")
	}
	if limit <= 0 || limit > int(driver.MaxDirPageLimit) {
		limit = int(driver.MaxDirPageLimit)
	}

	client := s.newOpenAPIClient(accessToken)
	result, err := client.GetFiles(ctx, &sdk115.GetFilesReq{
		CID:     strings.TrimSpace(cid),
		Limit:   int64(limit),
		Offset:  int64(offset),
		Stdir:   1,
		ShowDir: true,
	})
	if err != nil {
		return Web115ListResult{}, err
	}

	items := make([]Web115File, 0, len(result.Data))
	for _, file := range result.Data {
		if file.Fc != "0" {
			continue
		}
		items = append(items, Web115File{
			FileID:   strings.TrimSpace(file.Fid),
			Name:     file.Fn,
			PickCode: file.Pc,
			SHA1:     file.Sha1,
			IsFile:   false,
			Size:     file.FS,
			Complete: true,
		})
	}
	return Web115ListResult{
		Items: items,
		Total: result.Count,
	}, nil
}

// GetDirectoryEntriesWithOpenAPI returns one directory page ordered by the
// provider update time. It exposes the timestamps and completion flag needed
// by the durable incremental-monitor cursor.
func (s *Web115Service) GetDirectoryEntriesWithOpenAPI(
	ctx context.Context,
	accessToken string,
	cid string,
	offset int,
	limit int,
) (Web115ListResult, error) {
	accessToken = strings.TrimSpace(accessToken)
	if accessToken == "" {
		return Web115ListResult{}, fmt.Errorf("115 OpenAPI AccessToken 为空")
	}
	if limit <= 0 || limit > int(driver.MaxDirPageLimit) {
		limit = int(driver.MaxDirPageLimit)
	}
	client := s.newOpenAPIClient(accessToken)
	result, err := client.GetFiles(ctx, &sdk115.GetFilesReq{
		CID: strings.TrimSpace(cid), Limit: int64(limit), Offset: int64(offset),
		O: "user_utime", ASC: false, Stdir: 1, Cur: 1, ShowDir: true,
	})
	if err != nil {
		return Web115ListResult{}, err
	}
	items := make([]Web115File, 0, len(result.Data))
	for _, file := range result.Data {
		updatedAt := file.Upt
		if file.Uet > updatedAt {
			updatedAt = file.Uet
		}
		if file.UpPt > updatedAt {
			updatedAt = file.UpPt
		}
		isFile := file.Fc == "1"
		items = append(items, Web115File{
			FileID: strings.TrimSpace(file.Fid), ParentID: strings.TrimSpace(file.Pid),
			Name: strings.TrimSpace(file.Fn), PickCode: strings.TrimSpace(file.Pc),
			SHA1: strings.TrimSpace(file.Sha1), IsFile: isFile, Size: file.FS,
			UploadedAt: file.UpPt, UpdatedAt: updatedAt,
			Complete: !isFile || strings.TrimSpace(file.Fta) == "1",
		})
	}
	return Web115ListResult{Items: items, Total: result.Count}, nil
}

// web115BrowserUA 使用和 115 网页端完全一致的 UA，避免被风控识别为脚本客户端。
// 同步更新时，从浏览器 DevTools 里复制 https://webapi.115.com/files 请求的 User-Agent 整段。
const web115BrowserUA = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/125.0.0.0 Safari/537.36 115Browser/36.0.0 Chromium/125.0"

func (s *Web115Service) NewClient(cookie string) (*driver.Pan115Client, error) {
	return s.newClientWithContext(context.Background(), cookie, 0)
}

// NewClientWithContext creates the same web client while binding every SDK
// request to the caller's cancellation and deadline. Long-running automation
// actions use this path so shutdown and per-node timeouts remain effective.
func (s *Web115Service) NewClientWithContext(ctx context.Context, cookie string, timeout time.Duration) (*driver.Pan115Client, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	return s.newClientWithContext(ctx, cookie, timeout)
}

func (s *Web115Service) newClientWithContext(ctx context.Context, cookie string, timeout time.Duration, httpClients ...*http.Client) (*driver.Pan115Client, error) {
	cookie = normalizeCookie(cookie)
	credential, err := parse115Credential(cookie)
	if err != nil {
		return nil, err
	}

	client := driver.New(driver.UA(web115BrowserUA))
	if len(httpClients) > 0 && httpClients[0] != nil {
		// 秒传源读取在 CookieCheck 之前统一 Transport，包含初始化检查。
		client.SetHttpClient(httpClients[0]).SetUserAgent(web115BrowserUA)
	}
	if timeout > 0 {
		client.Client.SetTimeout(timeout)
	}
	client.Client.OnBeforeRequest(func(_ *resty.Client, request *resty.Request) error {
		request.SetContext(ctx)
		return nil
	})
	if uid, err := parse115UID(credential.UID); err == nil {
		client.UserID = uid
	}
	client.Client.
		SetCookieJar(nil).
		SetHeader("Cookie", cookie).
		SetHeader("Origin", "https://115.com").
		SetHeader("Referer", "https://115.com/").
		SetHeader("Accept", "*/*").
		SetHeader("Accept-Language", "zh-CN,zh;q=0.9").
		SetHeader("Sec-Fetch-Site", "same-site").
		SetHeader("Sec-Fetch-Mode", "cors").
		SetHeader("Sec-Fetch-Dest", "empty").
		SetHeader("sec-ch-ua", `"Chromium";v="125", "Not.A/Brand";v="24"`).
		SetHeader("sec-ch-ua-mobile", "?0").
		SetHeader("sec-ch-ua-platform", `"macOS"`)

	if err := check115CookieOnline(client); err != nil {
		if errors.Is(err, ErrWeb115CookieCheckTransient) {
			return nil, fmt.Errorf("115 Cookie 探活请求失败(网络/风控，不代表 Cookie 失效): %w", err)
		}
		return nil, fmt.Errorf("115 Cookie 无效: %w", err)
	}

	return client, nil
}

// ErrWeb115CookieCheckTransient 探活请求本身失败（网络错误、超时、HTTP 非 2xx、返回非 JSON 的风控页等），
// 无法判断 cookie 是否在线。与 driver.ErrBadCookie（115 明确返回 state=false）区分开。
var ErrWeb115CookieCheckTransient = errors.New("115 Cookie 探活请求异常")

// check115CookieOnline 等价于 driver.CookieCheck，但不吞掉请求错误：
// driver 版本会把任何网络/解析失败都报成 "bad cookie"，导致定时任务在 115 偶发抖动时误判 cookie 失效。
func check115CookieOnline(client *driver.Pan115Client) error {
	result := struct {
		State bool `json:"state"`
	}{}
	resp, err := client.NewRequest().
		SetQueryParam("_", driver.NowMilli().String()).
		ForceContentType("application/json").
		SetResult(&result).
		Get(driver.ApiStatusCheck)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrWeb115CookieCheckTransient, err)
	}
	if resp == nil {
		return fmt.Errorf("%w: 空响应", ErrWeb115CookieCheckTransient)
	}
	if resp.IsError() {
		return fmt.Errorf("%w: HTTP %d", ErrWeb115CookieCheckTransient, resp.StatusCode())
	}
	if !result.State {
		return driver.ErrBadCookie
	}
	return nil
}

func (s *Web115Service) BatchRename(client *driver.Pan115Client, renameMap map[string]string) error {
	if len(renameMap) == 0 {
		return nil
	}

	form := make(map[string]string, len(renameMap))
	for fileID, newName := range renameMap {
		if strings.TrimSpace(fileID) == "" || strings.TrimSpace(newName) == "" {
			continue
		}
		form[fmt.Sprintf("files_new_name[%s]", fileID)] = newName
	}
	if len(form) == 0 {
		return nil
	}

	result := driver.BasicResp{}
	req := client.NewRequest().
		SetFormData(form).
		ForceContentType("application/json;charset=UTF-8").
		SetResult(&result)
	resp, err := req.Post(driver.ApiFileRename)
	return driver.CheckErr(err, &result, resp)
}

func (s *Web115Service) MoveFiles(client *driver.Pan115Client, dirID string, fileIDs []string) error {
	if strings.TrimSpace(dirID) == "" || len(fileIDs) == 0 {
		return nil
	}
	return client.Move(dirID, fileIDs...)
}

func (s *Web115Service) DeleteFilesWithClient(client *driver.Pan115Client, fileIDs []string) error {
	if client == nil {
		return fmt.Errorf("115 客户端未初始化")
	}
	ids := make([]string, 0, len(fileIDs))
	for _, fileID := range fileIDs {
		fileID = strings.TrimSpace(fileID)
		if fileID == "" || fileID == "0" {
			continue
		}
		ids = append(ids, fileID)
	}
	if len(ids) == 0 {
		return fmt.Errorf("要删除的文件 ID 为空")
	}
	return client.Delete(ids...)
}

func (s *Web115Service) GetFileSupervisionWithClient(client *driver.Pan115Client, pickCode string) (Web115SupervisionInfo, error) {
	pickCode = strings.TrimSpace(pickCode)
	if pickCode == "" {
		return Web115SupervisionInfo{}, fmt.Errorf("pickcode 为空")
	}

	var result struct {
		State   *bool            `json:"state"`
		Code    int              `json:"code"`
		Errno   driver.StringInt `json:"errno"`
		ErrNo   int              `json:"errNo"`
		Error   string           `json:"error"`
		Message string           `json:"message"`
		Msg     string           `json:"msg"`
		Data    struct {
			FileID    string             `json:"file_id"`
			FileName  string             `json:"file_name"`
			FileSHA1  string             `json:"file_sha1"`
			FileSize  driver.StringInt64 `json:"file_size"`
			IsCollect driver.StringInt   `json:"is_collect"`
			FileType  driver.StringInt   `json:"file_type"`
			PickCode  string             `json:"pick_code"`
		} `json:"data"`
	}

	req := client.NewRequest().
		SetFormData(map[string]string{
			"pickcode":     pickCode,
			"preview_type": "file",
			"module":       "10",
		}).
		ForceContentType("application/json;charset=UTF-8").
		SetResult(&result)
	resp, err := req.Post("https://webapi.115.com/files/supervision")
	if err != nil {
		return Web115SupervisionInfo{}, err
	}
	raw := ""
	if resp != nil {
		raw = resp.String()
	}
	if result.State != nil && !*result.State {
		msg := firstNonEmptyString(result.Message, result.Msg, result.Error, raw)
		return Web115SupervisionInfo{}, fmt.Errorf("115 supervision 失败 code=%d errno=%d errNo=%d msg=%s", result.Code, int(result.Errno), result.ErrNo, msg)
	}
	if result.Code != 0 || int(result.Errno) != 0 || result.ErrNo != 0 {
		msg := firstNonEmptyString(result.Message, result.Msg, result.Error, raw)
		return Web115SupervisionInfo{}, fmt.Errorf("115 supervision 失败 code=%d errno=%d errNo=%d msg=%s", result.Code, int(result.Errno), result.ErrNo, msg)
	}

	return Web115SupervisionInfo{
		FileID:    strings.TrimSpace(result.Data.FileID),
		Name:      strings.TrimSpace(result.Data.FileName),
		PickCode:  firstNonEmptyString(result.Data.PickCode, pickCode),
		SHA1:      strings.ToUpper(strings.TrimSpace(result.Data.FileSHA1)),
		Size:      int64(result.Data.FileSize),
		IsCollect: int(result.Data.IsCollect) != 0,
		FileType:  int(result.Data.FileType),
	}, nil
}

// ResolveDirPathWithClient 通过 115 的 files/getid（SDK 的 DirName2CID）直接查询
// 整个目录路径对应的 CID。
//
// 语义：
//   - 路径完全存在         -> (cid, true, nil)
//   - 路径不完全存在       -> ("", false, nil)（115 通常返回 id="0"；统一视为 miss）
//   - cookie 失效 / 网络错误 -> ("", false, err)
//
// 调用方拿到 miss 时应回退到逐级 loadChildren 查找（可得到 existing_dir 与 missing_dirs）。
func (s *Web115Service) ResolveDirPathWithClient(client *driver.Pan115Client, dir string) (string, bool, error) {
	trimmed := strings.TrimSpace(dir)
	if trimmed == "" || trimmed == "/" {
		return "0", true, nil
	}
	resp, err := client.DirName2CID(trimmed)
	if err != nil {
		s.logger.Warnf("115 DirName2CID 失败 path=%q err=%v", trimmed, err)
		return "", false, err
	}
	cid := strings.TrimSpace(string(resp.CategoryID))
	if cid == "" || cid == "0" {
		return "", false, nil
	}
	return cid, true, nil
}

// MkdirWithClient 使用 cookie 会话（webapi.115.com/files/add）新建文件夹。
// 和列目录走同一套鉴权 + 浏览器指纹，避免 OpenAPI 侧的风控/重名异常。
// 返回新目录的 cid。
func (s *Web115Service) MkdirWithClient(client *driver.Pan115Client, parentID, name string) (string, error) {
	parentID = strings.TrimSpace(parentID)
	name = strings.TrimSpace(name)
	if parentID == "" {
		parentID = "0"
	}
	if name == "" {
		return "", fmt.Errorf("目录名不能为空")
	}
	return client.Mkdir(parentID, name)
}

// MkdirWithOpenAPI 使用目标账号 AccessToken 创建文件夹，
// 作为 Cookie WebAPI（webapi.115.com/files/add）失败后的回退。
func (s *Web115Service) MkdirWithOpenAPI(ctx context.Context, accessToken, parentID, name string) (string, error) {
	accessToken = strings.TrimSpace(accessToken)
	if accessToken == "" {
		return "", fmt.Errorf("115 OpenAPI AccessToken 为空")
	}
	parentID = strings.TrimSpace(parentID)
	name = strings.TrimSpace(name)
	if parentID == "" {
		parentID = "0"
	}
	if name == "" {
		return "", fmt.Errorf("目录名不能为空")
	}

	client := s.newOpenAPIClient(accessToken)
	result, err := client.Mkdir(ctx, parentID, name)
	if err != nil {
		return "", err
	}
	cid := strings.TrimSpace(result.FileID)
	if cid == "" {
		return "", fmt.Errorf("115 OpenAPI 创建目录成功但 file_id 为空")
	}
	return cid, nil
}

func parse115Credential(cookie string) (*driver.Credential, error) {
	cred := &driver.Credential{}
	if err := cred.FromCookie(cookie); err == nil {
		return cred, nil
	}

	parts := strings.Split(cookie, ";")
	values := make(map[string]string, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		pair := strings.SplitN(part, "=", 2)
		if len(pair) != 2 {
			continue
		}
		values[strings.ToUpper(strings.TrimSpace(pair[0]))] = strings.TrimSpace(pair[1])
	}

	cred.UID = values["UID"]
	cred.CID = values["CID"]
	cred.SEID = values["SEID"]
	cred.KID = values["KID"]

	if cred.UID == "" || cred.CID == "" || cred.SEID == "" {
		return nil, fmt.Errorf("解析 115 Cookie 失败，缺少 UID/CID/SEID")
	}

	return cred, nil
}

func parse115UID(uid string) (int64, error) {
	uid = strings.Trim(strings.TrimSpace(uid), `"'`)
	if parts := strings.Split(uid, "_"); len(parts) > 0 {
		uid = strings.TrimSpace(parts[0])
	}
	if uid == "" {
		return 0, fmt.Errorf("115 UID 为空")
	}
	parsed, err := strconv.ParseInt(uid, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("115 UID 非数字: %q", uid)
	}
	if parsed <= 0 {
		return 0, fmt.Errorf("115 UID 无效: %q", uid)
	}
	return parsed, nil
}

func normalizeCookie(cookie string) string {
	cookie = strings.TrimSpace(cookie)
	if strings.HasPrefix(strings.ToLower(cookie), "cookie:") {
		return strings.TrimSpace(cookie[len("cookie:"):])
	}
	return cookie
}

func firstNonEmptyString(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}
