package server

import (
	"errors"
	"net/http"

	"github.com/taigrr/crush/internal/backend"
	"github.com/taigrr/crush/internal/cluster"
	"github.com/taigrr/crush/internal/gitsync"
	"github.com/taigrr/crush/internal/proto"
)

func (s *Server) installGitSyncRoutes(mux *routeMux) {
	mux.HandleFunc("POST /v1/gitsync/summary", s.handleGitSyncSummary)
	mux.HandleFunc("POST /v1/gitsync/send", s.handleGitSyncSend)
}

// handleGitSyncSummary handles "summarize synced branches".
//
//	@Summary		Summarize synced branches
//	@Tags			gitsync
//	@Produce		json
//	@x-crush-scope	"never"
//	@Router			/gitsync/summary [post]
func (s *Server) handleGitSyncSummary(w http.ResponseWriter, r *http.Request) {
	req, ok := decodeBody[proto.GitSyncSummaryRequest](w, r)
	if !ok {
		return
	}
	jsonEncode(w, s.backend.GitSyncSummary(r.Context(), req))
}

// handleGitSyncSend handles "receive a branch update".
//
//	@Summary		Receive a branch update
//	@Tags			gitsync
//	@Produce		json
//	@x-crush-scope	"never"
//	@Router			/gitsync/send [post]
func (s *Server) handleGitSyncSend(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	req := backend.GitSyncSendRequest{
		Root:      q.Get("root"),
		HomeRel:   q.Get("home_rel"),
		Bootstrap: q.Get("bootstrap") != "",
		Branch:    q.Get("branch"),
		OriginURL: q.Get("origin_url"),
	}
	// The sender is the member whose certificate the cluster proxy
	// verified, never a claim in the request.
	from := ""
	if m, ok := cluster.CallerMember(r.Context()); ok {
		from = m.NodeID
	}
	body := http.MaxBytesReader(w, r.Body, backend.GitSyncMaxUpdate+1)
	res, err := s.backend.GitSyncReceive(r.Context(), from, req, body)
	switch {
	case err == nil:
		jsonEncode(w, res)
	case errors.Is(err, gitsync.ErrMissingObjects):
		jsonError(w, http.StatusUnprocessableEntity, err.Error())
	case errors.Is(err, gitsync.ErrTooLarge), isMaxBytes(err):
		jsonError(w, http.StatusRequestEntityTooLarge, err.Error())
	case errors.Is(err, gitsync.ErrInvalidSnapshot):
		jsonError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, backend.ErrGitSyncUnauthenticated):
		jsonError(w, http.StatusForbidden, err.Error())
	case errors.Is(err, backend.ErrGitSyncConflict):
		jsonError(w, http.StatusConflict, err.Error())
	case errors.Is(err, backend.ErrNoCluster):
		jsonError(w, http.StatusNotImplemented, err.Error())
	default:
		jsonError(w, http.StatusInternalServerError, err.Error())
	}
}

func isMaxBytes(err error) bool {
	var mbe *http.MaxBytesError
	return errors.As(err, &mbe)
}
