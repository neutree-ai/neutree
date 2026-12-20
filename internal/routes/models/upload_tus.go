package models

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/tus/tusd/v2/pkg/handler"
	"golang.org/x/exp/slog"

	"github.com/neutree-ai/neutree/internal/model_registry/bentoml"
)

// uploadPathMetadata is the tus Upload-Metadata key naming a file by its path
// in the session's manifest.
const uploadPathMetadata = "path"

type uploadSessionKey struct{}

// newTusHandler serves the tus protocol for files of the session the request
// context carries. The handler is shared by every registry; requests reach it
// only through serveTus, after authentication and the session lookup. admit
// refuses access to a file once its lock is held; see tusStore.GetUpload.
func newTusHandler(locker *leaseLocker, admit func(*bentoml.UploadSession) error) http.Handler {
	composer := handler.NewStoreComposer()
	composer.UseCore(tusStore{admit: admit})
	locker.UseIn(composer)

	tus, err := handler.NewUnroutedHandler(handler.Config{
		// Only used to build Location, which serveTus rewrites.
		BasePath:                "/",
		StoreComposer:           composer,
		DisableDownload:         true,
		DisableTermination:      true,
		Cors:                    &handler.CorsConfig{Disable: true},
		Logger:                  slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn})),
		PreUploadCreateCallback: preUploadCreate,
		AcquireLockTimeout:      locker.lockTimeout(),
	})
	if err != nil {
		// The config is static; this cannot fail at run time.
		panic(fmt.Sprintf("tus handler: %v", err))
	}

	return tus.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			tus.PostFile(w, r)
		case http.MethodHead:
			tus.HeadFile(w, r)
		case http.MethodPatch:
			tus.PatchFile(w, r)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
}

// serveTus hands a tus request to the shared handler with the session in the
// request context and the upload id as the path, which is where tusd reads it.
// The NFS lease taken by openUploadSession lasts as long as the request, so a
// long PATCH keeps the mount in place and an idle session holds nothing.
func (u *uploads) serveTus(c *gin.Context) {
	if c.Request.Method == http.MethodPatch {
		// Refused at once rather than queued: a proxy may time out a request
		// whose body nobody reads.
		select {
		case u.streams <- struct{}{}:
			defer func() { <-u.streams }()
		default:
			c.Header("Retry-After", strconv.Itoa(int(uploadStreamsRetryAfter.Seconds())))
			c.JSON(http.StatusServiceUnavailable, gin.H{
				"message": "this server is busy with other uploads; try again",
				"reason":  reasonTooManyUploads,
			})

			return
		}
	}

	handle, session := openUploadSession(c, u.deps)
	if session == nil {
		return
	}
	defer handle.client.Disconnect() //nolint:errcheck

	// tusd writes a POST body (creation-with-upload) without the stream token
	// and without re-reading the offset under the file's lock.
	if c.Request.Method == http.MethodPost && c.GetHeader("Content-Type") == tusChunkContentType {
		c.JSON(http.StatusBadRequest, gin.H{
			"message": "file data must be sent with PATCH after the file is created",
			"reason":  reasonInvalid,
		})

		return
	}

	if u.stopping() {
		respondUploadError(c, tusFailure, errServerStopping)

		return
	}

	// Refused before tusd waits for the file's lock, which a complete or delete
	// may hold; GetUpload checks again once the lock is taken.
	if err := u.admitFile(session); err != nil {
		respondUploadError(c, tusFailure, err)

		return
	}

	// On shutdown tusd stops reading the body, saves what it has and unlocks;
	// the client resumes on another replica.
	ctx, cancel := u.stoppable(c.Request.Context(), handler.ErrServerShutdown)
	defer cancel()

	r := c.Request.WithContext(context.WithValue(ctx, uploadSessionKey{}, session))
	target := *r.URL
	target.RawPath = ""

	var w http.ResponseWriter = c.Writer

	if file := c.Param("file"); file != "" {
		target.Path = session.Manifest.ID + "/" + file
	} else {
		w = &locationWriter{ResponseWriter: c.Writer, base: strings.TrimSuffix(c.Request.URL.Path, "/")}
	}

	r.URL = &target
	u.tus.ServeHTTP(w, r)
}

const tusFailure = "Failed to upload the file"

// tusChunkContentType marks a tus request body as file data; tusd matches it
// exactly.
const tusChunkContentType = "application/offset+octet-stream"

// admitFile refuses access to the session's files while a complete runs and
// after it has published.
func (u *uploads) admitFile(session *bentoml.UploadSession) error {
	rec, err := u.completion(session)
	if err != nil || rec == nil {
		return err
	}

	switch rec.Phase {
	case bentoml.UploadPhaseCompleting:
		return errUploadBusy
	case bentoml.UploadPhaseCompleted:
		return errUploadCompleted
	}

	return nil
}

// tusAPIError is e as a tusd error, with the JSON body the other upload
// requests answer with.
func tusAPIError(e apiError) handler.Error {
	body, err := json.Marshal(e)
	if err != nil {
		body = []byte(e.Message)
	}

	return handler.Error{
		ErrorCode: e.Reason,
		Message:   e.Message,
		HTTPResponse: handler.HTTPResponse{
			StatusCode: e.Status,
			Body:       string(body),
			Header:     handler.HTTPHeader{"Content-Type": "application/json; charset=utf-8"},
		},
	}
}

// locationWriter points Location at .../files/<index> under the path the
// request came in on, instead of tusd's base path.
type locationWriter struct {
	http.ResponseWriter
	base string
}

func (w *locationWriter) WriteHeader(code int) {
	if loc := w.Header().Get("Location"); loc != "" {
		w.Header().Set("Location", w.base+"/"+path.Base(loc))
	}

	w.ResponseWriter.WriteHeader(code)
}

// Unwrap lets tusd's http.ResponseController reach the connection deadlines.
func (w *locationWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func tusUploadID(sessionID string, index int) string {
	return sessionID + "/" + strconv.Itoa(index)
}

func sessionFromContext(ctx context.Context) (*bentoml.UploadSession, error) {
	session, ok := ctx.Value(uploadSessionKey{}).(*bentoml.UploadSession)
	if !ok {
		return nil, stderrors.New("tus request without an upload session")
	}

	return session, nil
}

func tusError(code string, status int, format string, args ...any) handler.Error {
	return handler.NewError(code, fmt.Sprintf(format, args...), status)
}

// preUploadCreate admits a file only if the session's manifest lists it with
// the same size, and names the upload <session>/<index>.
func preUploadCreate(hook handler.HookEvent) (handler.HTTPResponse, handler.FileInfoChanges, error) {
	none := handler.FileInfoChanges{}

	session, err := sessionFromContext(hook.Context)
	if err != nil {
		return handler.HTTPResponse{}, none, err
	}

	info := hook.Upload
	if info.SizeIsDeferred || info.IsPartial || info.IsFinal {
		return handler.HTTPResponse{}, none, tusError("ERR_UNSUPPORTED_UPLOAD", http.StatusBadRequest,
			"deferred length and concatenation are not supported; upload each file whole")
	}

	rel := info.MetaData[uploadPathMetadata]

	index, ok := session.FileIndex(rel)
	if !ok {
		return handler.HTTPResponse{}, none, tusError("ERR_FILE_NOT_IN_MANIFEST", http.StatusBadRequest,
			"file %q is not part of upload session %s; set the %q metadata to a path from the manifest", rel, session.Manifest.ID, uploadPathMetadata)
	}

	if want := session.Manifest.Files[index].Size; info.Size != want {
		return handler.HTTPResponse{}, none, tusError("ERR_SIZE_MISMATCH", http.StatusBadRequest,
			"file %q is %d bytes in the manifest but the upload declares %d", rel, want, info.Size)
	}

	return handler.HTTPResponse{}, handler.FileInfoChanges{ID: tusUploadID(session.Manifest.ID, index)}, nil
}

// tusStore is the tus DataStore over upload sessions. It keeps nothing itself:
// sizes come from the open file and the hash state from the session directory,
// so a resume works after a restart.
type tusStore struct {
	admit func(*bentoml.UploadSession) error
}

func (tusStore) locate(ctx context.Context, id string) (*bentoml.UploadSession, int, error) {
	session, err := sessionFromContext(ctx)
	if err != nil {
		return nil, 0, err
	}

	sid, file, ok := strings.Cut(id, "/")
	if !ok || sid != session.Manifest.ID {
		return nil, 0, handler.ErrNotFound
	}

	index, err := strconv.Atoi(file)
	if err != nil || index < 0 || index >= len(session.Manifest.Files) || strconv.Itoa(index) != file {
		return nil, 0, handler.ErrNotFound
	}

	return session, index, nil
}

func (s tusStore) NewUpload(ctx context.Context, info handler.FileInfo) (handler.Upload, error) {
	session, index, err := s.locate(ctx, info.ID)
	if err != nil {
		return nil, err
	}

	if err := session.CreateFile(index); err != nil {
		switch {
		case stderrors.Is(err, bentoml.ErrUploadFileExists):
			return nil, tusError("ERR_UPLOAD_EXISTS", http.StatusConflict,
				"%v; resume it at files/%d (see the session's status)", err, index)
		case stderrors.Is(err, bentoml.ErrUploadNotFound):
			return nil, handler.ErrNotFound
		}

		return nil, err
	}

	return &tusFile{session: session, index: index, id: info.ID}, nil
}

// GetUpload runs after tusd has taken the upload's lock, so the size it reads
// is not moving. A complete records that it runs and then waits until no
// file's lock is held, so a HEAD or PATCH that passed serveTus's check and
// takes its lock after the record is refused here, and one that took it
// before is waited for.
func (s tusStore) GetUpload(ctx context.Context, id string) (handler.Upload, error) {
	session, index, err := s.locate(ctx, id)
	if err != nil {
		return nil, err
	}

	if s.admit != nil {
		if err := s.admit(session); err != nil {
			return nil, tusAPIError(storeError(tusFailure, err, uploadErrorStatus, uploadPermissionHint))
		}
	}

	offset, created, err := session.FileOffset(index)
	if err != nil {
		return nil, err
	}

	if !created {
		return nil, handler.ErrNotFound
	}

	return &tusFile{session: session, index: index, id: id, offset: offset}, nil
}

type tusFile struct {
	session *bentoml.UploadSession
	index   int
	id      string
	offset  int64
}

func (f *tusFile) GetInfo(context.Context) (handler.FileInfo, error) {
	entry := f.session.Manifest.Files[f.index]

	return handler.FileInfo{
		ID:       f.id,
		Size:     entry.Size,
		Offset:   f.offset,
		MetaData: handler.MetaData{uploadPathMetadata: entry.Path},
	}, nil
}

func (f *tusFile) WriteChunk(_ context.Context, offset int64, src io.Reader) (int64, error) {
	n, err := f.session.WriteAt(f.index, offset, src)
	f.offset = offset + n

	return n, err
}

func (f *tusFile) GetReader(context.Context) (io.ReadCloser, error) {
	return nil, handler.ErrNotImplemented
}

func (f *tusFile) FinishUpload(context.Context) error { return nil }
