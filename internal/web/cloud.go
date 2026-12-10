package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"vetrolog/internal/cloud"
	"vetrolog/internal/cloud/api"
)

// cloudError maps a cloud error to a status the UI can act on; the message
// is always safe to show.
func cloudError(w http.ResponseWriter, err error) {
	status := http.StatusBadRequest
	var ae *api.Error
	switch {
	case errors.Is(err, cloud.ErrNotConfigured):
		status = http.StatusNotFound
	case errors.Is(err, api.ErrOffline), errors.Is(err, context.DeadlineExceeded):
		status = http.StatusServiceUnavailable
	case errors.Is(err, cloud.ErrNotSignedIn):
		status = http.StatusUnauthorized
	case errors.Is(err, cloud.ErrSyncOff), errors.Is(err, cloud.ErrChangedMeanwhile):
		status = http.StatusConflict
	case errors.As(err, &ae) && ae.Status >= 400 && ae.Status < 600:
		status = ae.Status
	}
	writeJSON(w, status, map[string]string{"error": err.Error()})
}

func (s *Server) registerCloudRoutes(mux *http.ServeMux) {
	run := func(pattern string, fn func(ctx context.Context) (any, error)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) { cloudRespond(w, r, fn) })
	}
	type keyReq struct {
		Key string `json:"key"`
	}
	type deviceReq struct {
		ID          string `json:"id"`
		Name        string `json:"name"`
		Fingerprint string `json:"fingerprint"`
	}

	mux.HandleFunc("GET /api/cloud/status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, s.cloud.Status())
	})
	run("POST /api/cloud/refresh", func(ctx context.Context) (any, error) {
		return s.cloud.Refresh(ctx)
	})
	run("POST /api/cloud/sync", func(ctx context.Context) (any, error) {
		err := s.cloud.SyncNow(ctx)
		return s.cloud.Status(), err
	})
	run("POST /api/cloud/sign-in", func(ctx context.Context) (any, error) {
		u, err := s.cloud.BeginSignIn(ctx)
		return map[string]string{"url": u}, err
	})
	run("POST /api/cloud/sign-in/code", func(ctx context.Context) (any, error) {
		return s.cloud.BeginCodeSignIn(ctx)
	})
	run("POST /api/cloud/sign-in/cancel", func(ctx context.Context) (any, error) {
		if s.cloud.Available() {
			s.cloud.CancelSignIn()
		}
		return nil, nil
	})
	run("POST /api/cloud/sign-out", func(ctx context.Context) (any, error) {
		return nil, s.cloud.SignOut(ctx)
	})
	run("POST /api/cloud/setup", func(ctx context.Context) (any, error) {
		k, err := s.cloud.SetupEncryption(ctx)
		return map[string]string{"recoveryKey": k}, err
	})
	run("POST /api/cloud/recovery/rotate", func(ctx context.Context) (any, error) {
		k, err := s.cloud.RotateRecoveryKey(ctx)
		return map[string]string{"recoveryKey": k}, err
	})
	mux.HandleFunc("GET /api/cloud/history", func(w http.ResponseWriter, r *http.Request) {
		cloudRespond(w, r, func(ctx context.Context) (any, error) {
			return s.cloud.History(ctx, r.URL.Query().Get("kind"), r.URL.Query().Get("id"))
		})
	})
	mux.HandleFunc("POST /api/cloud/history/restore", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Kind string `json:"kind"`
			ID   string `json:"id"`
			Rev  int64  `json:"rev"`
		}
		s.cloudWithBody(w, r, &req, func(ctx context.Context) (any, error) {
			return nil, s.cloud.RestoreVersion(ctx, req.Kind, req.ID, req.Rev)
		})
	})
	mux.HandleFunc("POST /api/cloud/restore-snapshot", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			At time.Time `json:"at"`
		}
		s.cloudWithBody(w, r, &req, func(ctx context.Context) (any, error) {
			n, err := s.cloud.RestoreSnapshot(ctx, req.At)
			return map[string]int{"restored": n}, err
		})
	})
	mux.HandleFunc("GET /api/cloud/export", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
		defer cancel()
		b, err := s.cloud.ExportAccount(ctx)
		if err != nil {
			cloudError(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Disposition", `attachment; filename="vetrolog-cloud-export.json"`)
		_, _ = w.Write(b)
	})
	mux.HandleFunc("POST /api/cloud/delete-account", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Confirm string `json:"confirm"`
		}
		s.cloudWithBody(w, r, &req, func(ctx context.Context) (any, error) { return nil, s.cloud.DeleteAccount(ctx, req.Confirm) })
	})
	run("GET /api/cloud/workspaces", func(ctx context.Context) (any, error) {
		return s.cloud.Workspaces()
	})
	run("GET /api/cloud/conflicts", func(ctx context.Context) (any, error) {
		return s.cloud.Conflicts(ctx)
	})
	mux.HandleFunc("POST /api/cloud/conflicts/dismiss", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID string `json:"id"`
		}
		s.cloudWithBody(w, r, &req, func(ctx context.Context) (any, error) { return nil, s.cloud.DismissConflict(ctx, req.ID) })
	})
	mux.HandleFunc("POST /api/cloud/recovery/confirm", func(w http.ResponseWriter, r *http.Request) {
		var req keyReq
		s.cloudWithBody(w, r, &req, func(ctx context.Context) (any, error) { return nil, s.cloud.ConfirmRecoveryKey(ctx, req.Key) })
	})
	mux.HandleFunc("POST /api/cloud/recovery/recover", func(w http.ResponseWriter, r *http.Request) {
		var req keyReq
		s.cloudWithBody(w, r, &req, func(ctx context.Context) (any, error) { return nil, s.cloud.RecoverWithKey(ctx, req.Key) })
	})
	run("GET /api/cloud/devices", func(ctx context.Context) (any, error) {
		return s.cloud.ListDevices(ctx)
	})
	mux.HandleFunc("POST /api/cloud/devices/approve", func(w http.ResponseWriter, r *http.Request) {
		var req deviceReq
		s.cloudWithBody(w, r, &req, func(ctx context.Context) (any, error) {
			return nil, s.cloud.ApproveDevice(ctx, req.ID, req.Fingerprint)
		})
	})
	mux.HandleFunc("POST /api/cloud/devices/deny", func(w http.ResponseWriter, r *http.Request) {
		var req deviceReq
		s.cloudWithBody(w, r, &req, func(ctx context.Context) (any, error) { return nil, s.cloud.DenyDevice(ctx, req.ID) })
	})
	mux.HandleFunc("POST /api/cloud/devices/revoke", func(w http.ResponseWriter, r *http.Request) {
		var req deviceReq
		s.cloudWithBody(w, r, &req, func(ctx context.Context) (any, error) {
			rotate, err := s.cloud.RevokeDevice(ctx, req.ID)
			return map[string]bool{"rotationRequired": rotate}, err
		})
	})
	mux.HandleFunc("POST /api/cloud/devices/rename", func(w http.ResponseWriter, r *http.Request) {
		var req deviceReq
		s.cloudWithBody(w, r, &req, func(ctx context.Context) (any, error) {
			return nil, s.cloud.RenameDevice(ctx, req.ID, req.Name)
		})
	})
}

// cloudWithBody decodes the request into body, then runs fn.
func (s *Server) cloudWithBody(w http.ResponseWriter, r *http.Request, body any, fn func(ctx context.Context) (any, error)) {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}
	cloudRespond(w, r, fn)
}

// cloudRespond runs fn with a bounded context and writes its result.
func cloudRespond(w http.ResponseWriter, r *http.Request, fn func(ctx context.Context) (any, error)) {
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	out, err := fn(ctx)
	if err != nil {
		cloudError(w, err)
		return
	}
	if out == nil {
		out = map[string]bool{"ok": true}
	}
	writeJSON(w, http.StatusOK, out)
}
