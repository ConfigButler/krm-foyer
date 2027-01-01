package peers

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/ConfigButler/krm-foyer/internal/metrics"
	"github.com/ConfigButler/krm-foyer/internal/session"
)

// ReceiverConfig is what a Receiver needs.
type ReceiverConfig struct {
	// Sealer opens notices: the one for session.PodNotice.
	Sealer *session.Sealer
	// End ends the responses open here of the session handle names.
	End     func(handle string)
	Logger  *slog.Logger
	Metrics *metrics.Metrics
}

// Receiver takes the notices of other pods.
type Receiver struct {
	cfg     ReceiverConfig
	refused quiet
}

// NewReceiver returns a Receiver for cfg.
func NewReceiver(cfg ReceiverConfig) *Receiver { return &Receiver{cfg: cfg} }

// Server serves r on addr, which must not be the origin's. Whoever reaches the port can send
// it anything, so it waits for nobody: a notice is small, and arrives at once or not at all.
func (r *Receiver) Server(addr string) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           r,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       5 * time.Second,
		WriteTimeout:      10 * time.Second,
		// Longer than a Sender keeps a connection, so that the Sender is the one to close it.
		IdleTimeout:    2 * idleConnection,
		MaxHeaderBytes: 4 << 10,
		// Without this, net/http answers "OPTIONS *" itself, with a 200.
		DisableGeneralOptionsHandler: true,
		ErrorLog:                     slog.NewLogLogger(r.cfg.Logger.Handler(), slog.LevelWarn),
	}
}

// ServeHTTP ends the responses of the session a genuine notice names, and answers 204.
// Anything else ends nothing and gets one answer, which does not say what was wrong; the log
// does. A genuine notice sent again within its minute is accepted again: it ends what that
// session has open by then, and nothing of another's.
func (r *Receiver) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	handle, err := r.open(w, req)
	if err != nil {
		r.cfg.Metrics.LogoutNoticeReceived(metrics.NoticeRefused)
		r.refused.warn(r.cfg.Logger, "logout notice refused", "from", req.RemoteAddr, "why", err)
		w.WriteHeader(http.StatusNotFound)
		return
	}
	r.cfg.End(handle)
	r.cfg.Metrics.LogoutNoticeReceived(metrics.NoticeAccepted)
	w.WriteHeader(http.StatusNoContent)
}

// open returns the handle in the notice req carries. Its errors are logged, so they never
// quote what was sent.
func (r *Receiver) open(w http.ResponseWriter, req *http.Request) (string, error) {
	// The target as it was sent: no query, and no other spelling of the path.
	if req.Method != http.MethodPost || req.RequestURI != Path {
		return "", errors.New("another method or path")
	}
	sealed, err := io.ReadAll(http.MaxBytesReader(w, req.Body, maxNotice))
	if err != nil {
		return "", errors.New("too large, or did not arrive whole")
	}
	plain, err := r.cfg.Sealer.Open(sealed, noticeContext)
	if err != nil {
		return "", err // one of the Sealer's two, which say nothing of the value
	}
	var n notice
	dec := json.NewDecoder(bytes.NewReader(plain))
	dec.DisallowUnknownFields()
	if dec.Decode(&n) != nil || dec.More() || n.Version != noticeVersion || !session.IsHandle(n.Handle) {
		return "", errors.New("sealed, but not a notice of this version")
	}
	if now, sent := time.Now(), time.UnixMilli(n.Sent); sent.Before(now.Add(-maxAge)) || sent.After(now.Add(maxAge)) {
		return "", errors.New("older than a minute, or as far ahead: a replay, or the pods' clocks differ")
	}
	return n.Handle, nil
}
