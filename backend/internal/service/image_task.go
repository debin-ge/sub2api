package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

const (
	ImageTaskStatusProcessing = "processing"
	ImageTaskStatusCompleted  = "completed"
	ImageTaskStatusFailed     = "failed"

	defaultImageTaskTTL              = 24 * time.Hour
	defaultImageTaskExecutionTimeout = 30 * time.Minute
)

var (
	ErrImageTaskNotFound    = infraerrors.New(http.StatusNotFound, "IMAGE_TASK_NOT_FOUND", "image task not found")
	ErrImageTaskForbidden   = infraerrors.New(http.StatusForbidden, "IMAGE_TASK_FORBIDDEN", "image task does not belong to this API key")
	ErrImageTaskUnavailable = infraerrors.New(http.StatusServiceUnavailable, "IMAGE_TASK_UNAVAILABLE", "image task storage is unavailable")
)

// ImageTaskRecord is the private Redis representation of an asynchronous image
// request. Ownership fields are intentionally omitted from the public view.
type ImageTaskRecord struct {
	ExecutionUntil int64 `json:"execution_until,omitempty"`
	// An upload claim is private. A reader sees processing until its owner
	// publishes a terminal record. Never re-upload after a lost response.
	UploadClaim string          `json:"upload_claim,omitempty"`
	UploadUntil int64           `json:"upload_until,omitempty"`
	ID          string          `json:"id"`
	UserID      int64           `json:"user_id"`
	APIKeyID    int64           `json:"api_key_id"`
	Status      string          `json:"status"`
	HTTPStatus  int             `json:"http_status,omitempty"`
	Result      json.RawMessage `json:"result,omitempty"`
	Error       json.RawMessage `json:"error,omitempty"`
	CreatedAt   int64           `json:"created_at"`
	CompletedAt *int64          `json:"completed_at,omitempty"`
	ExpiresAt   int64           `json:"expires_at"`
	// PendingToken and ExecutionDeadline are private admission metadata. Records
	// written before distributed admission do not contain these fields.
	PendingToken      string `json:"pending_token,omitempty"`
	ExecutionDeadline int64  `json:"execution_deadline,omitempty"`
}

// ImageTask is the API-safe task representation returned to callers.
type ImageTask struct {
	ID          string          `json:"id"`
	TaskID      string          `json:"task_id"`
	Object      string          `json:"object"`
	Status      string          `json:"status"`
	HTTPStatus  int             `json:"http_status,omitempty"`
	ImageURL    string          `json:"image_url,omitempty"`
	Result      json.RawMessage `json:"result,omitempty"`
	Error       json.RawMessage `json:"error,omitempty"`
	CreatedAt   int64           `json:"created_at"`
	CompletedAt *int64          `json:"completed_at,omitempty"`
	ExpiresAt   int64           `json:"expires_at"`
}

type ImageTaskOwner struct {
	UserID   int64
	APIKeyID int64
}

type ImageTaskStore interface {
	// CompareAndSwap must not recreate an expired record. A zero ttl
	// preserves the existing retention during the upload claim.
	CompareAndSwap(ctx context.Context, before, after *ImageTaskRecord, ttl time.Duration) (bool, error)
	Save(ctx context.Context, task *ImageTaskRecord, ttl time.Duration) error
	Get(ctx context.Context, id string) (*ImageTaskRecord, error)
}

// ImageTaskPendingCounter supports legacy diagnostic callers. Admission must
// use Reserve and ImageTaskPendingStore; a count is never an admission permit.
type ImageTaskPendingCounter interface {
	CountPendingForUser(ctx context.Context, userID int64) (int, error)
}

// imageTaskPendingGrace bounds cleanup after the absolute execution deadline.
// Result retention is independent from this admission reservation lifetime.
const imageTaskPendingGrace = time.Minute

// ImageStorageResolver reports the currently effective object-storage binding.
// It exists so the async image feature can be switched on and off from the admin
// UI without a restart: the wiring below is fixed at startup, but the answer to
// "is object storage configured right now" is re-read (and cached) per call.
type ImageStorageResolver func() (uploader *ImageResultUploader, enabled bool)

type ImageTaskService struct {
	store            ImageTaskStore
	uploader         *ImageResultUploader
	enabled          bool
	resolve          ImageStorageResolver
	ttl              time.Duration
	resultTTL        time.Duration
	executionTimeout time.Duration

	now func() time.Time

	// Legacy Create callers retain a local diagnostic count. The HTTP admission
	// path uses distributed reservations and never consults this map.
	pendingMu sync.Mutex
	pending   map[int64]map[string]time.Time
}

func NewImageTaskService(store ImageTaskStore) *ImageTaskService {
	return NewImageTaskServiceWithOptions(store, defaultImageTaskTTL, defaultImageTaskExecutionTimeout)
}

func NewImageTaskServiceWithOptions(store ImageTaskStore, ttl, executionTimeout time.Duration) *ImageTaskService {
	return NewImageTaskServiceWithResultTTL(store, ttl, executionTimeout, ttl)
}

func NewImageTaskServiceWithResultTTL(store ImageTaskStore, ttl, executionTimeout, resultTTL time.Duration) *ImageTaskService {
	if ttl <= 0 {
		ttl = defaultImageTaskTTL
	}
	if resultTTL <= 0 {
		resultTTL = defaultImageTaskTTL
	}
	if executionTimeout <= 0 {
		executionTimeout = defaultImageTaskExecutionTimeout
	}
	return &ImageTaskService{
		store:            store,
		ttl:              ttl,
		resultTTL:        resultTTL,
		executionTimeout: executionTimeout,
		now:              time.Now,
		pending:          make(map[int64]map[string]time.Time),
	}
}

// NewImageTaskServiceWithUploader 构造一个已启用的图片任务服务：结果会先经 uploader
// 转存到对象存储再落 Redis。uploader 为 nil 时不做转存（仅用于测试）。
func NewImageTaskServiceWithUploader(store ImageTaskStore, uploader *ImageResultUploader, ttl, executionTimeout time.Duration) *ImageTaskService {
	s := NewImageTaskServiceWithOptions(store, ttl, executionTimeout)
	s.uploader = uploader
	s.enabled = true
	return s
}

// NewImageTaskServiceWithResolver 构造一个由 resolver 决定启用状态的服务：
// 开关与凭证来自后台设置，保存后立即生效，无需重启。
func NewImageTaskServiceWithResolver(store ImageTaskStore, resolve ImageStorageResolver, ttl, executionTimeout time.Duration) *ImageTaskService {
	s := NewImageTaskServiceWithOptions(store, ttl, executionTimeout)
	s.resolve = resolve
	return s
}

func NewImageTaskServiceWithResolverAndResultTTL(store ImageTaskStore, resolve ImageStorageResolver, ttl, executionTimeout, resultTTL time.Duration) *ImageTaskService {
	s := NewImageTaskServiceWithResultTTL(store, ttl, executionTimeout, resultTTL)
	s.resolve = resolve
	return s
}

// current 返回当前生效的 uploader 与启用状态。
// 注入了 resolver 时以 resolver 为准（后台设置可热切换），否则回落到构造时固定的值。
func (s *ImageTaskService) current() (*ImageResultUploader, bool) {
	if s == nil {
		return nil, false
	}
	if s.resolve != nil {
		return s.resolve()
	}
	return s.uploader, s.enabled
}

// Enabled 表示异步图片任务功能是否可用（总开关 + 凭证齐全）。
// 关闭时 handler 直接返回 404，不创建任务、不写 Redis。
func (s *ImageTaskService) Enabled() bool {
	if s == nil || s.store == nil {
		return false
	}
	_, enabled := s.current()
	return enabled
}

// Pollable 表示已创建的任务能否被查询。
// 比 Enabled 弱：只要 store 可用即可，从而在功能被关掉后仍能取回进行中的任务结果。
func (s *ImageTaskService) Pollable() bool {
	return s != nil && s.store != nil
}

func (s *ImageTaskService) ExecutionTimeout() time.Duration {
	if s == nil || s.executionTimeout <= 0 {
		return defaultImageTaskExecutionTimeout
	}
	return s.executionTimeout
}

func (s *ImageTaskService) Create(ctx context.Context, owner ImageTaskOwner) (*ImageTask, error) {
	if s == nil || s.store == nil {
		return nil, ErrImageTaskUnavailable
	}
	now := s.clock().UTC()
	task := &ImageTaskRecord{
		ExecutionUntil: now.Add(s.ExecutionTimeout()).UnixMilli(),
		ID:             "imgtask_" + strings.ReplaceAll(uuid.NewString(), "-", ""),
		UserID:         owner.UserID,
		APIKeyID:       owner.APIKeyID,
		Status:         ImageTaskStatusProcessing,
		CreatedAt:      now.Unix(),
		ExpiresAt:      now.Add(s.ttl).Unix(),
	}
	if err := s.store.Save(ctx, task, s.ttl); err != nil {
		return nil, ErrImageTaskUnavailable.WithCause(err)
	}
	s.trackPending(task.UserID, task.ID, now)
	return imageTaskToPublic(task), nil
}

// CountPendingForUser is a legacy diagnostic view, not a distributed quota.
func (s *ImageTaskService) CountPendingForUser(ctx context.Context, userID int64) (int, error) {
	if s == nil || s.store == nil {
		return 0, ErrImageTaskUnavailable
	}
	if counter, ok := s.store.(ImageTaskPendingCounter); ok {
		return counter.CountPendingForUser(ctx, userID)
	}
	return s.countTrackedPending(userID), nil
}

func (s *ImageTaskService) clock() time.Time {
	if s != nil && s.now != nil {
		return s.now()
	}
	return time.Now()
}

// pendingStaleAfter 是本地追踪条目的最长存活时间。
func (s *ImageTaskService) pendingStaleAfter() time.Duration {
	return s.ExecutionTimeout() + imageTaskPendingGrace
}

func (s *ImageTaskService) trackPending(userID int64, taskID string, createdAt time.Time) {
	if s == nil || userID <= 0 || taskID == "" {
		return
	}
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	if s.pending == nil {
		s.pending = make(map[int64]map[string]time.Time)
	}
	tasks := s.pending[userID]
	if tasks == nil {
		tasks = make(map[string]time.Time)
		s.pending[userID] = tasks
	}
	tasks[taskID] = createdAt
}

func (s *ImageTaskService) untrackPending(userID int64, taskID string) {
	if s == nil {
		return
	}
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	tasks := s.pending[userID]
	if tasks == nil {
		return
	}
	delete(tasks, taskID)
	if len(tasks) == 0 {
		delete(s.pending, userID)
	}
}

// countTrackedPending 统计用户本地追踪的挂起任务数，顺带清理超过宽限仍未终结的条目。
func (s *ImageTaskService) countTrackedPending(userID int64) int {
	if s == nil {
		return 0
	}
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	tasks := s.pending[userID]
	if len(tasks) == 0 {
		return 0
	}
	cutoff := s.clock().Add(-s.pendingStaleAfter())
	for id, createdAt := range tasks {
		if createdAt.Before(cutoff) {
			delete(tasks, id)
		}
	}
	if len(tasks) == 0 {
		delete(s.pending, userID)
		return 0
	}
	return len(tasks)
}

func (s *ImageTaskService) Get(ctx context.Context, owner ImageTaskOwner, id string) (*ImageTask, error) {
	if s == nil || s.store == nil {
		return nil, ErrImageTaskUnavailable
	}
	task, err := s.store.Get(ctx, strings.TrimSpace(id))
	if err != nil {
		if errors.Is(err, ErrImageTaskNotFound) {
			return nil, ErrImageTaskNotFound
		}
		return nil, ErrImageTaskUnavailable.WithCause(err)
	}
	if task.UserID != owner.UserID || task.APIKeyID != owner.APIKeyID {
		// Do not reveal whether a random task ID exists for another caller.
		return nil, ErrImageTaskNotFound
	}
	if s.expired(task) {
		// Time out abandoned work only after verifying ownership. This never
		// authorizes a retry, a refund or a second model execution.
		if err := s.timeout(ctx, task); err != nil {
			return nil, err
		}
		task, err = s.store.Get(ctx, task.ID)
		if err != nil {
			return nil, imageTaskStoreError(err)
		}
		if task.UserID != owner.UserID || task.APIKeyID != owner.APIKeyID {
			return nil, ErrImageTaskNotFound
		}
	}
	return imageTaskToPublic(task), nil
}

// expired reports whether nobody can publish this task any more: its upload
// claim, its execution window, or (for reserved tasks) its admission deadline
// has passed. Reserved tasks get the cleanup grace on top of the deadline: the
// submitter's own worker is the preferred writer of the final failure, and a
// crashed one cannot complete its in-process work.
func (s *ImageTaskService) expired(task *ImageTaskRecord) bool {
	if task == nil || task.Status != ImageTaskStatusProcessing {
		return false
	}
	now := s.clock()
	switch {
	case task.UploadClaim != "":
		return task.UploadUntil > 0 && now.UnixMilli() >= task.UploadUntil
	case task.ExecutionUntil > 0:
		return now.UnixMilli() >= task.ExecutionUntil
	default:
		return task.ExecutionDeadline > 0 && now.After(time.UnixMilli(task.ExecutionDeadline).Add(imageTaskPendingGrace))
	}
}

func (s *ImageTaskService) timeout(ctx context.Context, task *ImageTaskRecord) error {
	message := "image task timed out"
	if task.UploadClaim == "" && task.ExecutionUntil == 0 && task.ExecutionDeadline > 0 {
		message = "image generation task expired before completion"
	}
	return s.finish(ctx, task, ImageTaskStatusFailed, http.StatusGatewayTimeout, nil, imageTaskErrorJSON("timeout_error", message))
}

func (s *ImageTaskService) Complete(ctx context.Context, id string, statusCode int, result json.RawMessage) error {
	task, err := s.processingTask(ctx, id)
	if err != nil || task == nil {
		return err
	}
	if task.ExecutionDeadline > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, time.UnixMilli(task.ExecutionDeadline))
		defer cancel()
	}
	if ctx.Err() != nil {
		return ErrImageTaskReservationExpired
	}
	if !json.Valid(result) {
		return s.finish(ctx, task, ImageTaskStatusFailed, http.StatusBadGateway, nil, imageTaskErrorJSON("api_error", "upstream returned a non-JSON image response"))
	}
	uploader, enabled := s.current()
	if s.resolve != nil && (!enabled || uploader == nil) {
		return s.finish(ctx, task, ImageTaskStatusFailed, http.StatusServiceUnavailable, nil, imageTaskErrorJSON("api_error", "image storage unavailable"))
	}
	if uploader != nil {
		// The native uploader uses deterministic object keys. Acquiring the
		// claim AFTER Rewrite would still let a losing worker replace bytes.
		claim := *task
		claim.UploadClaim = uuid.NewString()
		uploadCtx, cancel := context.WithTimeout(ctx, s.ExecutionTimeout())
		defer cancel()
		deadline, _ := uploadCtx.Deadline()
		claim.UploadUntil = deadline.UnixMilli()
		ok, err := s.store.CompareAndSwap(ctx, task, &claim, 0)
		if err != nil {
			return imageTaskStoreError(err)
		}
		if !ok {
			return nil
		}
		task = &claim
		rewritten, err := uploader.Rewrite(uploadCtx, id, result)
		if err != nil {
			// 转存失败不回退存 base64，避免大 blob 撑爆 Redis：直接把任务标记为失败。
			logger.L().Error("image_task.offload_failed", zap.String("task_id", id), zap.Error(err))
			return s.finish(ctx, task, ImageTaskStatusFailed, http.StatusBadGateway, nil, imageTaskErrorJSON("api_error", "failed to store generated image to object storage"))
		}
		if s.expired(task) {
			return s.timeout(ctx, task)
		}
		if firstImageTaskURL(rewritten) == "" {
			return s.finish(ctx, task, ImageTaskStatusFailed, http.StatusBadGateway, nil, imageTaskErrorJSON("api_error", "image storage returned no image"))
		}
		result = rewritten
	}
	return s.finish(ctx, task, ImageTaskStatusCompleted, statusCode, result, nil)
}

func imageTaskStoreError(err error) error {
	if errors.Is(err, ErrImageTaskNotFound) {
		return ErrImageTaskNotFound
	}
	return ErrImageTaskUnavailable.WithCause(err)
}

// processingTask loads a task that this caller may still finish. It returns nil
// when the task is already terminal or another worker owns the upload.
func (s *ImageTaskService) processingTask(ctx context.Context, id string) (*ImageTaskRecord, error) {
	if s == nil || s.store == nil {
		return nil, ErrImageTaskUnavailable
	}
	task, err := s.store.Get(ctx, id)
	if err != nil {
		return nil, imageTaskStoreError(err)
	}
	if s.expired(task) {
		return nil, s.timeout(ctx, task)
	}
	if task.Status != ImageTaskStatusProcessing || task.UploadClaim != "" {
		return nil, nil
	}
	return task, nil
}

func (s *ImageTaskService) Fail(ctx context.Context, id string, statusCode int, taskErr json.RawMessage) error {
	task, err := s.processingTask(ctx, id)
	if task == nil || err != nil {
		return err
	}
	if !json.Valid(taskErr) {
		taskErr = imageTaskErrorJSON("api_error", "image generation failed")
	}
	return s.finish(ctx, task, ImageTaskStatusFailed, statusCode, nil, taskErr)
}

// finish publishes the first terminal state. Losing the race to another writer
// is not an error. Tasks admitted through a reservation also give back their
// shared pending slot in the same storage operation.
func (s *ImageTaskService) finish(ctx context.Context, task *ImageTaskRecord, status string, statusCode int, result, taskErr json.RawMessage) error {
	now := s.clock().UTC()
	if status == ImageTaskStatusCompleted && task.ExecutionDeadline > 0 && !now.Before(time.UnixMilli(task.ExecutionDeadline)) {
		return ErrImageTaskReservationExpired
	}
	next := *task
	completedAt := now.Unix()
	next.UploadUntil, next.ExecutionUntil = 0, 0
	next.Status, next.HTTPStatus = status, statusCode
	next.Result, next.Error = result, taskErr
	next.CompletedAt = &completedAt
	next.ExpiresAt = now.Add(s.resultTTL).Unix()
	if task.PendingToken != "" {
		store, ok := s.store.(ImageTaskTerminalStore)
		if !ok {
			return ErrImageTaskUnavailable
		}
		// next still names the upload claim held by this writer (if any) so the
		// store can reject a writer that does not own the upload.
		if err := store.FinishImageTask(ctx, &next, s.resultTTL); err != nil {
			return imageTaskStoreError(err)
		}
	} else {
		next.UploadClaim = ""
		if _, err := s.store.CompareAndSwap(ctx, task, &next, s.resultTTL); err != nil {
			return imageTaskStoreError(err)
		}
	}
	s.untrackPending(task.UserID, task.ID)
	return nil
}

func imageTaskToPublic(task *ImageTaskRecord) *ImageTask {
	if task == nil {
		return nil
	}
	return &ImageTask{
		ID:          task.ID,
		TaskID:      task.ID,
		Object:      "image.generation.task",
		Status:      task.Status,
		HTTPStatus:  task.HTTPStatus,
		ImageURL:    firstImageTaskURL(task.Result),
		Result:      task.Result,
		Error:       task.Error,
		CreatedAt:   task.CreatedAt,
		CompletedAt: task.CompletedAt,
		ExpiresAt:   task.ExpiresAt,
	}
}

func firstImageTaskURL(result json.RawMessage) string {
	if len(result) == 0 || !json.Valid(result) {
		return ""
	}
	var response struct {
		Data []struct {
			URL string `json:"url"`
		} `json:"data"`
	}
	if json.Unmarshal(result, &response) != nil || len(response.Data) == 0 {
		return ""
	}
	return strings.TrimSpace(response.Data[0].URL)
}

func imageTaskErrorJSON(errorType, message string) json.RawMessage {
	data, _ := json.Marshal(map[string]string{"type": errorType, "message": message})
	return data
}
