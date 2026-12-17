package transfer

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// mockOSSServer 模拟阿里云 OSS 的 PutObject / InitiateMultipartUpload / UploadPart / CompleteMultipartUpload 接口。
type mockOSSServer struct {
	server *httptest.Server

	mu                    sync.Mutex
	activeTokens          map[string]bool
	nextUploadSeq         int
	initiateCount         int
	putCount              int
	completeCount         int
	partUploadCounts      map[int32]int
	uploads               map[string]*mockMultipartSession
	completedObjects      map[string][]byte
	lastCallbackHeader    string
	lastCallbackVarHeader string

	// 可注入测试钩子。
	onUploadPart       func(partNum int32, uploadID string, req *http.Request) (int, string)
	onPutObject        func(req *http.Request) (int, string)
	onComplete         func(uploadID string, req *http.Request) (int, string)
	putResponseStatus  int
	putResponseBody    string
	compResponseStatus int
	compResponseBody   string
	stsErrorCode       string
}

type mockMultipartSession struct {
	bucket string
	key    string
	parts  map[int32]mockStoredPart
}

type mockStoredPart struct {
	etag string
	data []byte
}

func newMockOSSServer(t *testing.T, initialToken string) *mockOSSServer {
	t.Helper()
	m := &mockOSSServer{
		activeTokens:       map[string]bool{initialToken: true},
		partUploadCounts:   make(map[int32]int),
		uploads:            make(map[string]*mockMultipartSession),
		completedObjects:   make(map[string][]byte),
		putResponseStatus:  http.StatusOK,
		putResponseBody:    `{"state":true,"code":0,"data":{"file_id":"900719925474099999","pick_code":"pk-put-001"}}`,
		compResponseStatus: http.StatusOK,
		compResponseBody:   `{"state":true,"code":0,"data":{"file_id":"900719925474099888","pick_code":"pk-mp-001"}}`,
		stsErrorCode:       "SecurityTokenExpired",
	}
	m.server = httptest.NewServer(http.HandlerFunc(m.handle))
	t.Cleanup(m.server.Close)
	return m
}

func (m *mockOSSServer) setValidTokens(tokens ...string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.activeTokens = make(map[string]bool, len(tokens))
	for _, tok := range tokens {
		m.activeTokens[tok] = true
	}
}

func (m *mockOSSServer) setSTSErrorCode(code string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stsErrorCode = code
}

func (m *mockOSSServer) writeOSSError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>%s</Code><Message>%s</Message><RequestId>req-mock-1</RequestId></Error>`, code, msg)
}

func (m *mockOSSServer) handle(w http.ResponseWriter, r *http.Request) {
	// 1. 校验 STS Token。
	token := r.Header.Get("X-Oss-Security-Token")
	m.mu.Lock()
	tokenOK := m.activeTokens[token]
	stsCode := m.stsErrorCode
	m.mu.Unlock()
	if !tokenOK {
		m.writeOSSError(w, http.StatusForbidden, stsCode, "The security token you provided has expired.")
		return
	}

	// 路径风格：/<bucket>/<key...>
	trimmed := strings.TrimPrefix(r.URL.Path, "/")
	parts := strings.SplitN(trimmed, "/", 2)
	if len(parts) != 2 {
		m.writeOSSError(w, http.StatusBadRequest, "InvalidURI", "missing bucket/key")
		return
	}
	bucket, key := parts[0], parts[1]
	query := r.URL.Query()

	switch {
	case r.Method == http.MethodPost && query.Has("uploads"):
		m.handleInitiate(w, bucket, key)
	case r.Method == http.MethodPut && query.Has("uploadId") && query.Has("partNumber"):
		m.handleUploadPart(w, r, query.Get("uploadId"), query.Get("partNumber"))
	case r.Method == http.MethodPost && query.Has("uploadId"):
		m.handleComplete(w, r, bucket, key, query.Get("uploadId"))
	case r.Method == http.MethodPut:
		m.handlePutObject(w, r, bucket, key)
	default:
		m.writeOSSError(w, http.StatusNotFound, "NotImplemented", r.Method+" "+r.URL.String())
	}
}

func (m *mockOSSServer) handleInitiate(w http.ResponseWriter, bucket, key string) {
	m.mu.Lock()
	m.nextUploadSeq++
	m.initiateCount++
	uploadID := fmt.Sprintf("mock-upload-%d", m.nextUploadSeq)
	m.uploads[uploadID] = &mockMultipartSession{
		bucket: bucket,
		key:    key,
		parts:  make(map[int32]mockStoredPart),
	}
	m.mu.Unlock()

	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><InitiateMultipartUploadResult><Bucket>%s</Bucket><Key>%s</Key><UploadId>%s</UploadId></InitiateMultipartUploadResult>`, bucket, key, uploadID)
}

func (m *mockOSSServer) handleUploadPart(w http.ResponseWriter, r *http.Request, uploadID, partNumStr string) {
	partNum64, err := strconv.ParseInt(partNumStr, 10, 32)
	if err != nil {
		m.writeOSSError(w, http.StatusBadRequest, "InvalidPart", "invalid part number")
		return
	}
	partNum := int32(partNum64)

	body, err := io.ReadAll(r.Body)
	if err != nil {
		m.writeOSSError(w, http.StatusInternalServerError, "ReadError", err.Error())
		return
	}

	m.mu.Lock()
	hook := m.onUploadPart
	sess, exists := m.uploads[uploadID]
	m.mu.Unlock()

	if hook != nil {
		if status, code := hook(partNum, uploadID, r); status != 0 {
			m.writeOSSError(w, status, code, "injected upload part error")
			return
		}
	}
	if !exists {
		m.writeOSSError(w, http.StatusNotFound, "NoSuchUpload", "The specified upload does not exist.")
		return
	}

	sum := md5.Sum(body)
	etag := `"` + strings.ToUpper(hex.EncodeToString(sum[:])) + `"`

	m.mu.Lock()
	sess.parts[partNum] = mockStoredPart{etag: etag, data: body}
	m.partUploadCounts[partNum]++
	m.mu.Unlock()

	w.Header().Set("ETag", etag)
	w.WriteHeader(http.StatusOK)
}

type xmlCompleteMultipartUpload struct {
	Parts []struct {
		PartNumber int32  `xml:"PartNumber"`
		ETag       string `xml:"ETag"`
	} `xml:"Part"`
}

func (m *mockOSSServer) handleComplete(w http.ResponseWriter, r *http.Request, bucket, key, uploadID string) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		m.writeOSSError(w, http.StatusInternalServerError, "ReadError", err.Error())
		return
	}

	m.mu.Lock()
	hook := m.onComplete
	sess, exists := m.uploads[uploadID]
	respStatus := m.compResponseStatus
	respBody := m.compResponseBody
	m.lastCallbackHeader = r.Header.Get("X-Oss-Callback")
	m.lastCallbackVarHeader = r.Header.Get("X-Oss-Callback-Var")
	m.mu.Unlock()

	if hook != nil {
		if status, code := hook(uploadID, r); status != 0 {
			m.writeOSSError(w, status, code, "injected complete error")
			return
		}
	}
	if !exists {
		m.writeOSSError(w, http.StatusNotFound, "NoSuchUpload", "The specified upload does not exist.")
		return
	}

	var reqXML xmlCompleteMultipartUpload
	if err := xml.Unmarshal(body, &reqXML); err != nil {
		m.writeOSSError(w, http.StatusBadRequest, "MalformedXML", err.Error())
		return
	}

	var assembled bytes.Buffer
	for _, p := range reqXML.Parts {
		stored, ok := sess.parts[p.PartNumber]
		if !ok || stored.etag != p.ETag {
			m.writeOSSError(w, http.StatusBadRequest, "InvalidPart", fmt.Sprintf("part %d missing or ETag mismatch", p.PartNumber))
			return
		}
		assembled.Write(stored.data)
	}

	m.mu.Lock()
	m.completeCount++
	m.completedObjects[bucket+"/"+key] = assembled.Bytes()
	delete(m.uploads, uploadID)
	m.mu.Unlock()

	if respStatus == http.StatusNonAuthoritativeInfo {
		m.writeOSSError(w, http.StatusNonAuthoritativeInfo, "CallbackFailed", "115 callback HTTP 203")
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("ETag", `"mock-complete-etag"`)
	w.WriteHeader(respStatus)
	_, _ = io.WriteString(w, respBody)
}

func (m *mockOSSServer) handlePutObject(w http.ResponseWriter, r *http.Request, bucket, key string) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		m.writeOSSError(w, http.StatusInternalServerError, "ReadError", err.Error())
		return
	}

	m.mu.Lock()
	hook := m.onPutObject
	respStatus := m.putResponseStatus
	respBody := m.putResponseBody
	m.lastCallbackHeader = r.Header.Get("X-Oss-Callback")
	m.lastCallbackVarHeader = r.Header.Get("X-Oss-Callback-Var")
	m.mu.Unlock()

	if hook != nil {
		if status, code := hook(r); status != 0 {
			m.writeOSSError(w, status, code, "injected put error")
			return
		}
	}

	sum := md5.Sum(body)
	etag := `"` + strings.ToUpper(hex.EncodeToString(sum[:])) + `"`

	m.mu.Lock()
	m.putCount++
	m.completedObjects[bucket+"/"+key] = body
	m.mu.Unlock()

	if respStatus == http.StatusNonAuthoritativeInfo {
		m.writeOSSError(w, http.StatusNonAuthoritativeInfo, "CallbackFailed", "115 callback HTTP 203")
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("ETag", etag)
	w.WriteHeader(respStatus)
	_, _ = io.WriteString(w, respBody)
}

func testCallbackPair() (string, string) {
	cb := `{"callbackUrl":"https://callback.example.com/115","callbackBody":"bucket=${bucket}&object=${object}"}`
	cbVar := `{"x:pick_code":"demo-pick-code","x:target":"U_1_0"}`
	return cb, cbVar
}

func TestOSSUploader_DirectPutObject(t *testing.T) {
	mock := newMockOSSServer(t, "sts-token-v1")
	cb, cbVar := testCallbackPair()

	for _, tc := range []struct {
		name string
		size int
	}{
		{name: "zero_byte_file", size: 0},
		{name: "small_file_64kib", size: 64 * int(KiB)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := makeDeterministicData(tc.size)
			filePath := filepath.Join(t.TempDir(), tc.name+".dat")
			if err := os.WriteFile(filePath, data, 0o444); err != nil {
				t.Fatalf("write fixture: %v", err)
			}

			var progressMu sync.Mutex
			var snapshots []ProgressSnapshot

			uploader := NewOSSUploader(
				WithPartSizeOverride(128*KiB),
				WithProgressInterval(0),
			)
			res, err := uploader.Upload(context.Background(), UploadRequest{
				FilePath: filePath,
				Target: UploadTarget{
					FileIndexID: "fi-small",
					Bucket:      "mock-bucket",
					ObjectKey:   "small/" + tc.name,
					Endpoint:    mock.server.URL,
					Credentials: STSCredentials{
						AccessKeyID:     "test-ak-1",
						AccessKeySecret: "test-sk-1",
						SecurityToken:   "sts-token-v1",
					},
					Callback:    cb,
					CallbackVar: cbVar,
				},
				OnProgress: func(s ProgressSnapshot) {
					progressMu.Lock()
					snapshots = append(snapshots, s)
					progressMu.Unlock()
				},
			})
			if err != nil {
				t.Fatalf("Upload failed: %v", err)
			}
			if res.Multipart {
				t.Fatalf("expected direct PutObject, got Multipart=true")
			}
			if res.FileID != "900719925474099999" || res.PickCode != "pk-put-001" {
				t.Fatalf("unexpected callback result: %+v", res)
			}
			if res.Size != int64(tc.size) || res.BytesUploaded != int64(tc.size) {
				t.Fatalf("unexpected byte counts: %+v", res)
			}

			mock.mu.Lock()
			stored := mock.completedObjects["mock-bucket/small/"+tc.name]
			gotCB := mock.lastCallbackHeader
			gotCBVar := mock.lastCallbackVarHeader
			mock.mu.Unlock()

			if !bytes.Equal(stored, data) {
				t.Fatalf("uploaded object bytes mismatch (got %d bytes, want %d bytes)", len(stored), len(data))
			}
			if dec, err := base64.StdEncoding.DecodeString(gotCB); err != nil || string(dec) != cb {
				t.Fatalf("x-oss-callback mismatch: %q (err=%v)", string(dec), err)
			}
			if dec, err := base64.StdEncoding.DecodeString(gotCBVar); err != nil || string(dec) != cbVar {
				t.Fatalf("x-oss-callback-var mismatch: %q (err=%v)", string(dec), err)
			}

			progressMu.Lock()
			if len(snapshots) == 0 || snapshots[len(snapshots)-1].BytesTransferred != int64(tc.size) {
				t.Fatalf("expected final progress snapshot with BytesTransferred=%d, got %+v", tc.size, snapshots)
			}
			progressMu.Unlock()
		})
	}
}

func TestOSSUploader_MultipartResumeFromCheckpoint(t *testing.T) {
	ctx := context.Background()
	database := openTestDBWithFileIndex(t, "fi-resume-1")
	store := NewSQLiteCheckpointStore(database)
	mock := newMockOSSServer(t, "sts-token-v1")
	cb, cbVar := testCallbackPair()

	// 520 KiB 文件，128 KiB 分片 => 5 片（前 4 片各 128 KiB，最后 1 片 8 KiB）。
	data := makeDeterministicData(520 * int(KiB))
	filePath := filepath.Join(t.TempDir(), "movie.mkv")
	if err := os.WriteFile(filePath, data, 0o444); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	hashRes, err := HashFileSinglePass(ctx, filePath)
	if err != nil {
		t.Fatalf("HashFileSinglePass: %v", err)
	}

	// 第一次上传：在第 3 片上传时主动取消 ctx，模拟断网/进程重启。
	run1Ctx, cancelRun1 := context.WithCancel(ctx)
	mock.mu.Lock()
	mock.onUploadPart = func(partNum int32, _ string, _ *http.Request) (int, string) {
		if partNum == 3 {
			cancelRun1()
			return http.StatusInternalServerError, "SimulatedDisconnect"
		}
		return 0, ""
	}
	mock.mu.Unlock()

	uploader := NewOSSUploader(
		WithCheckpointStore(store),
		WithPartSizeOverride(128*KiB),
		WithProgressInterval(0),
	)

	target := UploadTarget{
		FileIndexID: "fi-resume-1",
		FullSHA1:    hashRes.FullSHA1,
		Bucket:      "mock-bucket",
		ObjectKey:   "videos/movie.mkv",
		Endpoint:    mock.server.URL,
		Credentials: STSCredentials{
			AccessKeyID:     "test-ak-1",
			AccessKeySecret: "test-sk-1",
			SecurityToken:   "sts-token-v1",
		},
		Callback:    cb,
		CallbackVar: cbVar,
	}

	if _, err := uploader.Upload(run1Ctx, UploadRequest{FilePath: filePath, Target: target}); err == nil {
		t.Fatalf("expected run 1 to fail due to simulated interruption")
	}

	// 校验 SQLite upload_checkpoints 已落盘前 2 片 ETag。
	cp, err := store.GetValid(ctx, "fi-resume-1", CheckpointMatch{
		Bucket:    target.Bucket,
		ObjectKey: target.ObjectKey,
		Endpoint:  target.Endpoint,
		FileSize:  int64(len(data)),
		FullSHA1:  hashRes.FullSHA1,
	})
	if err != nil || cp == nil {
		t.Fatalf("expected persisted checkpoint after run 1, got (%+v, %v)", cp, err)
	}
	if len(cp.UploadedParts) != 2 || cp.UploadedParts[0].PartNumber != 1 || cp.UploadedParts[1].PartNumber != 2 {
		t.Fatalf("expected exactly parts 1 & 2 persisted, got %+v", cp.UploadedParts)
	}

	// 第二次启动：移除故障注入，重新构造全新 OSSUploader，应仅上传 3/4/5 片。
	mock.mu.Lock()
	mock.onUploadPart = nil
	mock.mu.Unlock()

	var resumedSnapshots []ProgressSnapshot
	uploader2 := NewOSSUploader(
		WithCheckpointStore(store),
		WithPartSizeOverride(128*KiB),
		WithProgressInterval(0),
	)
	res, err := uploader2.Upload(ctx, UploadRequest{
		FilePath: filePath,
		Target:   target,
		OnProgress: func(s ProgressSnapshot) {
			resumedSnapshots = append(resumedSnapshots, s)
		},
	})
	if err != nil {
		t.Fatalf("resumed upload failed: %v", err)
	}

	if !res.Multipart || res.TotalParts != 5 || res.ResumedParts != 2 {
		t.Fatalf("unexpected resume metadata: %+v", res)
	}
	// 本次应仅新传后 3 片（520 KiB - 256 KiB = 264 KiB）。
	wantBytesUploaded := int64(len(data)) - 2*128*KiB
	if res.BytesUploaded != wantBytesUploaded {
		t.Fatalf("expected BytesUploaded=%d, got %d", wantBytesUploaded, res.BytesUploaded)
	}
	if res.FileID != "900719925474099888" {
		t.Fatalf("unexpected FileID: %s", res.FileID)
	}

	mock.mu.Lock()
	initCount := mock.initiateCount
	counts := make(map[int32]int, len(mock.partUploadCounts))
	for k, v := range mock.partUploadCounts {
		counts[k] = v
	}
	assembled := mock.completedObjects["mock-bucket/videos/movie.mkv"]
	mock.mu.Unlock()

	if initCount != 1 {
		t.Fatalf("expected InitiateMultipartUpload to be called once across resume, got %d", initCount)
	}
	for partNum := int32(1); partNum <= 5; partNum++ {
		if counts[partNum] != 1 {
			t.Fatalf("part %d upload count mismatch: expected 1 (no re-upload of completed parts), got %d", partNum, counts[partNum])
		}
	}
	if sha1UpperHex(assembled) != hashRes.FullSHA1 {
		t.Fatalf("reassembled object SHA-1 mismatch")
	}

	// 上传完成后，upload_checkpoints 必须已被原子清理。
	afterCP, err := store.GetValid(ctx, "fi-resume-1", CheckpointMatch{
		Bucket:    target.Bucket,
		ObjectKey: target.ObjectKey,
		FileSize:  int64(len(data)),
	})
	if err != nil || afterCP != nil {
		t.Fatalf("expected checkpoint deleted after completion, got (%+v, %v)", afterCP, err)
	}
	if len(resumedSnapshots) == 0 || !resumedSnapshots[len(resumedSnapshots)-1].Resumed {
		t.Fatalf("expected resumed flag in progress snapshots")
	}
}

func TestOSSUploader_STSRefreshMidMultipartAndProactive(t *testing.T) {
	ctx := context.Background()

	t.Run("reactive_SecurityTokenExpired_mid_multipart", func(t *testing.T) {
		database := openTestDBWithFileIndex(t, "fi-sts-1")
		store := NewSQLiteCheckpointStore(database)
		mock := newMockOSSServer(t, "sts-old")
		cb, cbVar := testCallbackPair()

		data := makeDeterministicData(512 * int(KiB))
		filePath := filepath.Join(t.TempDir(), "sts-reactive.bin")
		if err := os.WriteFile(filePath, data, 0o444); err != nil {
			t.Fatalf("write fixture: %v", err)
		}

		// 第 2 片上传成功后使 sts-old 失效，仅接受 sts-new，验证第 3 片自动触发 STSRefresher 换签并续传。
		var expiredOnce atomic.Bool
		mock.mu.Lock()
		mock.onUploadPart = func(partNum int32, _ string, _ *http.Request) (int, string) {
			if partNum == 2 && expiredOnce.CompareAndSwap(false, true) {
				// 允许第 2 片正常返回成功，同时把服务端合法 token 切换为 sts-new，使第 3 片收到 SecurityTokenExpired。
				mock.setValidTokens("sts-new")
			}
			return 0, ""
		}
		mock.mu.Unlock()

		var refreshCalls atomic.Int32
		uploader := NewOSSUploader(
			WithCheckpointStore(store),
			WithPartSizeOverride(128*KiB),
		)

		res, err := uploader.Upload(ctx, UploadRequest{
			FilePath: filePath,
			Target: UploadTarget{
				FileIndexID: "fi-sts-1",
				Bucket:      "mock-bucket",
				ObjectKey:   "sts/reactive.bin",
				Endpoint:    mock.server.URL,
				Credentials: STSCredentials{
					AccessKeyID:     "test-ak-old",
					AccessKeySecret: "test-sk-old",
					SecurityToken:   "sts-old",
				},
				Callback:    cb,
				CallbackVar: cbVar,
			},
			STSRefresher: func(context.Context) (STSCredentials, error) {
				refreshCalls.Add(1)
				return STSCredentials{
					AccessKeyID:     "test-ak-new",
					AccessKeySecret: "test-sk-new",
					SecurityToken:   "sts-new",
				}, nil
			},
		})
		if err != nil {
			t.Fatalf("upload with STS refresh failed: %v", err)
		}
		if refreshCalls.Load() != 1 {
			t.Fatalf("expected exactly 1 STSRefresher call, got %d", refreshCalls.Load())
		}
		if res.TotalParts != 4 || res.FileID != "900719925474099888" {
			t.Fatalf("unexpected upload result: %+v", res)
		}

		mock.mu.Lock()
		assembled := mock.completedObjects["mock-bucket/sts/reactive.bin"]
		part1Count := mock.partUploadCounts[1]
		part2Count := mock.partUploadCounts[2]
		mock.mu.Unlock()

		// 已完成的第 1、2 片绝不可被丢弃重传。
		if part1Count != 1 || part2Count != 1 {
			t.Fatalf("completed parts were re-uploaded: p1=%d p2=%d", part1Count, part2Count)
		}
		if !bytes.Equal(assembled, data) {
			t.Fatalf("reassembled data mismatch after STS refresh")
		}
	})

	t.Run("reactive_InvalidAccessKeyId_on_PutObject", func(t *testing.T) {
		mock := newMockOSSServer(t, "sts-fresh")
		mock.setSTSErrorCode("InvalidAccessKeyId")
		cb, cbVar := testCallbackPair()

		data := makeDeterministicData(32 * int(KiB))
		filePath := filepath.Join(t.TempDir(), "sts-invalid-ak.bin")
		if err := os.WriteFile(filePath, data, 0o444); err != nil {
			t.Fatalf("write fixture: %v", err)
		}

		var refreshCalls atomic.Int32
		uploader := NewOSSUploader(WithPartSizeOverride(128 * KiB))
		res, err := uploader.Upload(ctx, UploadRequest{
			FilePath: filePath,
			Target: UploadTarget{
				Bucket:    "mock-bucket",
				ObjectKey: "sts/invalid-ak.bin",
				Endpoint:  mock.server.URL,
				Credentials: STSCredentials{
					AccessKeyID:     "test-ak-expired",
					AccessKeySecret: "test-sk-expired",
					SecurityToken:   "sts-expired",
				},
				Callback:    cb,
				CallbackVar: cbVar,
			},
			STSRefresher: func(context.Context) (STSCredentials, error) {
				refreshCalls.Add(1)
				return STSCredentials{
					AccessKeyID:     "test-ak-fresh",
					AccessKeySecret: "test-sk-fresh",
					SecurityToken:   "sts-fresh",
				}, nil
			},
		})
		if err != nil {
			t.Fatalf("upload failed after InvalidAccessKeyId refresh: %v", err)
		}
		if refreshCalls.Load() != 1 || res.FileID != "900719925474099999" {
			t.Fatalf("unexpected refreshCalls=%d res=%+v", refreshCalls.Load(), res)
		}
	})

	t.Run("proactive_refresh_before_expiration", func(t *testing.T) {
		mock := newMockOSSServer(t, "sts-proactive-new")
		cb, cbVar := testCallbackPair()

		now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		data := makeDeterministicData(16 * int(KiB))
		filePath := filepath.Join(t.TempDir(), "sts-proactive.bin")
		if err := os.WriteFile(filePath, data, 0o444); err != nil {
			t.Fatalf("write fixture: %v", err)
		}

		var refreshCalls atomic.Int32
		uploader := NewOSSUploader(
			WithPartSizeOverride(128*KiB),
			WithSTSRefreshAhead(2*time.Minute),
			WithUploaderClock(func() time.Time { return now }),
		)
		res, err := uploader.Upload(ctx, UploadRequest{
			FilePath: filePath,
			Target: UploadTarget{
				Bucket:    "mock-bucket",
				ObjectKey: "sts/proactive.bin",
				Endpoint:  mock.server.URL,
				Credentials: STSCredentials{
					AccessKeyID:     "test-ak-soon",
					AccessKeySecret: "test-sk-soon",
					SecurityToken:   "sts-soon-expiring", // 服务端不接受此 token，必须提前换签才能一次成功
					Expiration:      now.Add(30 * time.Second),
				},
				Callback:    cb,
				CallbackVar: cbVar,
			},
			STSRefresher: func(context.Context) (STSCredentials, error) {
				refreshCalls.Add(1)
				return STSCredentials{
					AccessKeyID:     "test-ak-new",
					AccessKeySecret: "test-sk-new",
					SecurityToken:   "sts-proactive-new",
					Expiration:      now.Add(1 * time.Hour),
				}, nil
			},
		})
		if err != nil {
			t.Fatalf("proactive STS refresh upload failed: %v", err)
		}
		if refreshCalls.Load() != 1 || res.FileID != "900719925474099999" {
			t.Fatalf("expected 1 proactive refresh call, got %d (res=%+v)", refreshCalls.Load(), res)
		}
	})

	t.Run("reactive_STS_expired_on_CompleteMultipartUpload", func(t *testing.T) {
		database := openTestDBWithFileIndex(t, "fi-sts-complete")
		store := NewSQLiteCheckpointStore(database)
		mock := newMockOSSServer(t, "sts-old")
		cb, cbVar := testCallbackPair()

		data := makeDeterministicData(300 * int(KiB))
		filePath := filepath.Join(t.TempDir(), "sts-complete.bin")
		if err := os.WriteFile(filePath, data, 0o444); err != nil {
			t.Fatalf("write fixture: %v", err)
		}

		// 最后一片上传完成后令 sts-old 失效，验证 CompleteMultipartUpload 换签后直接合并，不重传任何分片。
		mock.mu.Lock()
		mock.onUploadPart = func(partNum int32, _ string, _ *http.Request) (int, string) {
			if partNum == 3 {
				mock.setValidTokens("sts-complete-new")
			}
			return 0, ""
		}
		mock.mu.Unlock()

		var refreshCalls atomic.Int32
		uploader := NewOSSUploader(
			WithCheckpointStore(store),
			WithPartSizeOverride(128*KiB),
		)
		res, err := uploader.Upload(ctx, UploadRequest{
			FilePath: filePath,
			Target: UploadTarget{
				FileIndexID: "fi-sts-complete",
				Bucket:      "mock-bucket",
				ObjectKey:   "sts/complete.bin",
				Endpoint:    mock.server.URL,
				Credentials: STSCredentials{
					AccessKeyID:     "test-ak-old",
					AccessKeySecret: "test-sk-old",
					SecurityToken:   "sts-old",
				},
				Callback:    cb,
				CallbackVar: cbVar,
			},
			STSRefresher: func(context.Context) (STSCredentials, error) {
				refreshCalls.Add(1)
				return STSCredentials{
					AccessKeyID:     "test-ak-new",
					AccessKeySecret: "test-sk-new",
					SecurityToken:   "sts-complete-new",
				}, nil
			},
		})
		if err != nil {
			t.Fatalf("upload failed on CompleteMultipartUpload STS refresh: %v", err)
		}
		if refreshCalls.Load() != 1 || res.FileID != "900719925474099888" {
			t.Fatalf("unexpected result: refreshCalls=%d res=%+v", refreshCalls.Load(), res)
		}
		mock.mu.Lock()
		for p := int32(1); p <= 3; p++ {
			if mock.partUploadCounts[p] != 1 {
				t.Fatalf("part %d re-uploaded: count=%d", p, mock.partUploadCounts[p])
			}
		}
		mock.mu.Unlock()
	})

	t.Run("sts_expired_without_refresher_or_refresher_error", func(t *testing.T) {
		mock := newMockOSSServer(t, "sts-other")
		cb, cbVar := testCallbackPair()

		filePath := filepath.Join(t.TempDir(), "sts-err.bin")
		if err := os.WriteFile(filePath, makeDeterministicData(16*int(KiB)), 0o444); err != nil {
			t.Fatalf("write fixture: %v", err)
		}

		uploader := NewOSSUploader(WithPartSizeOverride(128 * KiB))
		target := UploadTarget{
			Bucket:    "mock-bucket",
			ObjectKey: "sts/err.bin",
			Endpoint:  mock.server.URL,
			Credentials: STSCredentials{
				AccessKeyID:     "test-ak",
				AccessKeySecret: "test-sk",
				SecurityToken:   "sts-expired",
			},
			Callback:    cb,
			CallbackVar: cbVar,
		}

		// 未配置 STSRefresher 时返回 ErrSTSExpired。
		if _, err := uploader.Upload(ctx, UploadRequest{FilePath: filePath, Target: target}); !errors.Is(err, ErrSTSExpired) {
			t.Fatalf("expected ErrSTSExpired, got %v", err)
		}

		// STSRefresher 报错时返回 ErrSTSRefreshFailed。
		refErr := errors.New("upstream 115 resume endpoint unavailable")
		_, err := uploader.Upload(ctx, UploadRequest{
			FilePath: filePath,
			Target:   target,
			STSRefresher: func(context.Context) (STSCredentials, error) {
				return STSCredentials{}, refErr
			},
		})
		if !errors.Is(err, ErrSTSRefreshFailed) || !errors.Is(err, refErr) {
			t.Fatalf("expected ErrSTSRefreshFailed wrapping refErr, got %v", err)
		}
	})
}

func TestOSSUploader_CallbackFailureNeverMarkedSuccess(t *testing.T) {
	ctx := context.Background()
	cb, cbVar := testCallbackPair()

	badResponses := []struct {
		name    string
		status  int
		body    string
		wantErr error
	}{
		{
			name:    "http200_state_false",
			status:  http.StatusOK,
			body:    `{"state":false,"code":50003,"message":"115 callback rejected"}`,
			wantErr: ErrCallbackFailed,
		},
		{
			name:    "http200_invalid_json",
			status:  http.StatusOK,
			body:    `<html>502 bad gateway</html>`,
			wantErr: ErrInvalidCallbackResponse,
		},
		{
			name:    "http200_empty_body",
			status:  http.StatusOK,
			body:    ``,
			wantErr: ErrInvalidCallbackResponse,
		},
		{
			name:    "http200_missing_file_id",
			status:  http.StatusOK,
			body:    `{"state":true,"data":{}}`,
			wantErr: ErrCallbackFailed,
		},
		{
			name:    "http203_callback_failed",
			status:  http.StatusNonAuthoritativeInfo,
			body:    ``,
			wantErr: ErrCallbackFailed,
		},
	}

	// 同时覆盖 PutObject（小文件直传）与 CompleteMultipartUpload（分片合并）。
	modes := []struct {
		name      string
		fileSize  int
		multipart bool
	}{
		{name: "put_object", fileSize: 32 * int(KiB), multipart: false},
		{name: "complete_multipart", fileSize: 300 * int(KiB), multipart: true},
	}

	for _, mode := range modes {
		for _, tc := range badResponses {
			t.Run(mode.name+"_"+tc.name, func(t *testing.T) {
				database := openTestDBWithFileIndex(t, "fi-cb-fail")
				store := NewSQLiteCheckpointStore(database)
				mock := newMockOSSServer(t, "sts-token-v1")
				mock.mu.Lock()
				mock.putResponseStatus = tc.status
				mock.putResponseBody = tc.body
				mock.compResponseStatus = tc.status
				mock.compResponseBody = tc.body
				mock.mu.Unlock()

				filePath := filepath.Join(t.TempDir(), mode.name+"_"+tc.name+".bin")
				if err := os.WriteFile(filePath, makeDeterministicData(mode.fileSize), 0o444); err != nil {
					t.Fatalf("write fixture: %v", err)
				}

				uploader := NewOSSUploader(
					WithCheckpointStore(store),
					WithPartSizeOverride(128*KiB),
				)
				_, err := uploader.Upload(ctx, UploadRequest{
					FilePath: filePath,
					Target: UploadTarget{
						FileIndexID: "fi-cb-fail",
						Bucket:      "mock-bucket",
						ObjectKey:   "cb-fail/" + mode.name + "/" + tc.name,
						Endpoint:    mock.server.URL,
						Credentials: STSCredentials{
							AccessKeyID:     "test-ak-1",
							AccessKeySecret: "test-sk-1",
							SecurityToken:   "sts-token-v1",
						},
						Callback:    cb,
						CallbackVar: cbVar,
					},
				})
				if err == nil {
					t.Fatalf("expected upload to fail on bad callback (%s/%s), got nil", mode.name, tc.name)
				}
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("expected error wrapping %v, got %v", tc.wantErr, err)
				}

				// 分片合并阶段一旦到达 OSS 并终结，失效断点必须已清理，防止后续重试死循环。
				if mode.multipart {
					cp, cpErr := store.GetValid(ctx, "fi-cb-fail", CheckpointMatch{
						Bucket:    "mock-bucket",
						ObjectKey: "cb-fail/" + mode.name + "/" + tc.name,
						FileSize:  int64(mode.fileSize),
					})
					if cpErr != nil || cp != nil {
						t.Fatalf("expected terminated multipart checkpoint cleaned up, got (%+v, %v)", cp, cpErr)
					}
				}
			})
		}
	}
}

func TestOSSUploader_RateLimitAndHotAdjustmentIntegration(t *testing.T) {
	ctx := context.Background()
	cb, cbVar := testCallbackPair()

	t.Run("fixed_rate_limit", func(t *testing.T) {
		mock := newMockOSSServer(t, "sts-token-v1")
		data := makeDeterministicData(160 * int(KiB))
		filePath := filepath.Join(t.TempDir(), "rate-fixed.bin")
		if err := os.WriteFile(filePath, data, 0o444); err != nil {
			t.Fatalf("write fixture: %v", err)
		}

		limiter := NewRateLimiter(160) // 160 KB/s => 160 KiB 理论耗时约 1.0s
		uploader := NewOSSUploader(WithPartSizeOverride(64 * KiB))

		start := time.Now()
		res, err := uploader.Upload(ctx, UploadRequest{
			FilePath: filePath,
			Target: UploadTarget{
				Bucket:    "mock-bucket",
				ObjectKey: "rate/fixed.bin",
				Endpoint:  mock.server.URL,
				Credentials: STSCredentials{
					AccessKeyID:     "test-ak-1",
					AccessKeySecret: "test-sk-1",
					SecurityToken:   "sts-token-v1",
				},
				Callback:    cb,
				CallbackVar: cbVar,
			},
			RateLimiter: limiter,
		})
		if err != nil {
			t.Fatalf("rate-limited upload failed: %v", err)
		}
		elapsed := time.Since(start)
		if elapsed < 700*time.Millisecond || elapsed > 1800*time.Millisecond {
			t.Fatalf("expected 160KiB @ 160KB/s upload within [700ms, 1800ms], got %v", elapsed)
		}
		if res.Size != int64(len(data)) {
			t.Fatalf("unexpected size: %d", res.Size)
		}
	})

	t.Run("hot_rate_increase_mid_upload", func(t *testing.T) {
		mock := newMockOSSServer(t, "sts-token-v1")
		data := makeDeterministicData(256 * int(KiB))
		filePath := filepath.Join(t.TempDir(), "rate-hot.bin")
		if err := os.WriteFile(filePath, data, 0o444); err != nil {
			t.Fatalf("write fixture: %v", err)
		}

		// 初始 32 KB/s（256 KiB 理论需 8s），200ms 后热调至不限速，应在 1.5s 内结束。
		limiter := NewRateLimiter(32)
		go func() {
			time.Sleep(200 * time.Millisecond)
			limiter.SetLimitKBps(0)
		}()

		uploader := NewOSSUploader(WithPartSizeOverride(128 * KiB))
		start := time.Now()
		res, err := uploader.Upload(ctx, UploadRequest{
			FilePath: filePath,
			Target: UploadTarget{
				Bucket:    "mock-bucket",
				ObjectKey: "rate/hot.bin",
				Endpoint:  mock.server.URL,
				Credentials: STSCredentials{
					AccessKeyID:     "test-ak-1",
					AccessKeySecret: "test-sk-1",
					SecurityToken:   "sts-token-v1",
				},
				Callback:    cb,
				CallbackVar: cbVar,
			},
			RateLimiter: limiter,
		})
		if err != nil {
			t.Fatalf("hot-adjusted upload failed: %v", err)
		}
		elapsed := time.Since(start)
		if elapsed < 180*time.Millisecond || elapsed > 1500*time.Millisecond {
			t.Fatalf("expected hot-adjusted upload within [180ms, 1500ms], got %v", elapsed)
		}
		if res.FileID != "900719925474099888" {
			t.Fatalf("unexpected FileID: %s", res.FileID)
		}

		mock.mu.Lock()
		assembled := mock.completedObjects["mock-bucket/rate/hot.bin"]
		mock.mu.Unlock()
		if !bytes.Equal(assembled, data) {
			t.Fatalf("uploaded bytes mismatch after hot rate change")
		}
	})
}

func TestOSSUploader_NoSuchUploadAutoRestart(t *testing.T) {
	ctx := context.Background()
	database := openTestDBWithFileIndex(t, "fi-stale-upload")
	store := NewSQLiteCheckpointStore(database)
	mock := newMockOSSServer(t, "sts-token-v1")
	cb, cbVar := testCallbackPair()

	data := makeDeterministicData(300 * int(KiB))
	filePath := filepath.Join(t.TempDir(), "stale.bin")
	if err := os.WriteFile(filePath, data, 0o444); err != nil {
		t.Fatalf("write fixture: %v", err)
	}

	// 预置一个在 OSS 侧已不存在的 upload_id 断点，验证引擎自动清理旧断点并完整重传。
	if err := store.Save(ctx, &UploadCheckpoint{
		FileIndexID: "fi-stale-upload",
		UploadID:    "expired-upload-id-on-oss",
		Bucket:      "mock-bucket",
		ObjectKey:   "stale/file.bin",
		Endpoint:    mock.server.URL,
		PartSize:    128 * KiB,
		FileSize:    int64(len(data)),
		UploadedParts: []UploadedPart{
			{PartNumber: 1, ETag: `"stale-etag-1"`, Size: 128 * KiB},
		},
		ExpiresAt: time.Now().UTC().Add(2 * time.Hour),
	}); err != nil {
		t.Fatalf("seed stale checkpoint: %v", err)
	}

	uploader := NewOSSUploader(
		WithCheckpointStore(store),
		WithPartSizeOverride(128*KiB),
	)
	res, err := uploader.Upload(ctx, UploadRequest{
		FilePath: filePath,
		Target: UploadTarget{
			FileIndexID: "fi-stale-upload",
			Bucket:      "mock-bucket",
			ObjectKey:   "stale/file.bin",
			Endpoint:    mock.server.URL,
			Credentials: STSCredentials{
				AccessKeyID:     "test-ak-1",
				AccessKeySecret: "test-sk-1",
				SecurityToken:   "sts-token-v1",
			},
			Callback:    cb,
			CallbackVar: cbVar,
		},
	})
	if err != nil {
		t.Fatalf("auto-restart after NoSuchUpload failed: %v", err)
	}
	if res.FileID != "900719925474099888" || res.ResumedParts != 0 || res.BytesUploaded != int64(len(data)) {
		t.Fatalf("unexpected restart result: %+v", res)
	}

	mock.mu.Lock()
	assembled := mock.completedObjects["mock-bucket/stale/file.bin"]
	mock.mu.Unlock()
	if !bytes.Equal(assembled, data) {
		t.Fatalf("assembled bytes mismatch after NoSuchUpload recovery")
	}
}

func TestResolveOSSRegion(t *testing.T) {
	cases := []struct {
		endpoint string
		explicit string
		want     string
	}{
		{endpoint: "https://oss-cn-shenzhen.aliyuncs.com", explicit: "", want: "cn-shenzhen"},
		{endpoint: "http://oss-cn-hangzhou-internal.aliyuncs.com", explicit: "", want: "cn-hangzhou"},
		{endpoint: "oss-ap-southeast-1.aliyuncs.com", explicit: "", want: "ap-southeast-1"},
		{endpoint: "https://oss-cn-shanghai.dualstack.aliyuncs.com", explicit: "", want: "cn-shanghai"},
		{endpoint: "https://oss-cn-shenzhen.aliyuncs.com", explicit: "cn-beijing", want: "cn-beijing"},
		{endpoint: "http://127.0.0.1:8080", explicit: "", want: defaultFallbackRegion},
	}

	for _, tc := range cases {
		if got := resolveOSSRegion(tc.endpoint, tc.explicit); got != tc.want {
			t.Fatalf("resolveOSSRegion(%q, %q): want %q, got %q", tc.endpoint, tc.explicit, tc.want, got)
		}
	}
}
