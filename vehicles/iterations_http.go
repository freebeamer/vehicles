package vehicles

import (
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
)

const (
	// MaxBINSize fits every image core handles today (MEVD17 full reads
	// are 4 MiB; MG1 full reads are up to 16 MiB) with room to spare.
	MaxBINSize        = 32 << 20
	MaxDefinitionSize = 16 << 20
	maxFieldSize      = 16 << 10
)

func (s *Server) routeIterations() {
	m := s.mux
	m.HandleFunc("GET /v1/vehicles/{vehicle}/iterations", s.member("maps.read", s.listIterations))
	m.HandleFunc("POST /v1/vehicles/{vehicle}/iterations", s.member("maps.upload", s.uploadIteration))
	m.HandleFunc("GET /v1/vehicles/{vehicle}/iterations/{number}", s.member("maps.read", s.getIteration))
	m.HandleFunc("GET /v1/vehicles/{vehicle}/iterations/{number}/bin", s.member("maps.read", s.downloadFile(false)))
	m.HandleFunc("GET /v1/vehicles/{vehicle}/iterations/{number}/definition", s.member("maps.read", s.downloadFile(true)))
}

func iterationError(w http.ResponseWriter, r *http.Request, err error) bool {
	switch {
	case errors.Is(err, ErrTooLarge):
		writeError(w, http.StatusRequestEntityTooLarge, "too_large", err.Error())
	case errors.Is(err, ErrEmptyFile), errors.Is(err, ErrUnknownDefinition), errors.Is(err, ErrBadParent):
		writeError(w, http.StatusBadRequest, "invalid", err.Error())
	case errors.Is(err, ErrBlobMissing), errors.Is(err, ErrBlobCorrupt):
		internalError(w, r, err)
	default:
		return storeError(w, r, err)
	}
	return true
}

func iterationNumber(w http.ResponseWriter, r *http.Request) (int, bool) {
	n, err := strconv.Atoi(r.PathValue("number"))
	if err != nil || n < 1 {
		writeError(w, http.StatusNotFound, "not_found", "")
		return 0, false
	}
	return n, true
}

func (s *Server) listIterations(w http.ResponseWriter, r *http.Request, c caller) {
	id, ok := vehicleID(w, r)
	if !ok {
		return
	}
	list, err := s.store.Iterations(r.Context(), c.garageID, id)
	if !iterationError(w, r, err) {
		writeJSON(w, http.StatusOK, map[string]any{"iterations": list})
	}
}

func (s *Server) getIteration(w http.ResponseWriter, r *http.Request, c caller) {
	id, ok := vehicleID(w, r)
	if !ok {
		return
	}
	n, ok := iterationNumber(w, r)
	if !ok {
		return
	}
	it, err := s.store.Iteration(r.Context(), c.garageID, id, n, nil)
	if !iterationError(w, r, err) {
		writeJSON(w, http.StatusOK, it)
	}
}

// uploadIteration takes multipart/form-data with a "bin" file, an
// optional "definition" file (.xdf, .a2l or .mapdef), and optional
// "kind", "parent" (iteration number) and "notes" fields. Files are
// streamed to disk, never held whole in a form buffer.
func (s *Server) uploadIteration(w http.ResponseWriter, r *http.Request, c caller) {
	vid, ok := vehicleID(w, r)
	if !ok {
		return
	}
	if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt != "multipart/form-data" {
		writeError(w, http.StatusUnsupportedMediaType, "bad_request", "expected multipart/form-data")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, MaxBINSize+MaxDefinitionSize+1<<20)
	mr, err := r.MultipartReader()
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid multipart body")
		return
	}
	in := NewIteration{TechnicianID: c.accountID, TechnicianName: c.name}
	defer func() {
		if in.BIN != nil {
			in.BIN.Discard()
		}
		if in.Definition != nil {
			in.Definition.Discard()
		}
	}()
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			writeError(w, http.StatusBadRequest, "bad_request", "invalid multipart body")
			return
		}
		name := part.FormName()
		switch name {
		case "bin", "definition":
			if (name == "bin" && in.BIN != nil) || (name == "definition" && in.Definition != nil) {
				writeError(w, http.StatusBadRequest, "invalid", "only one "+name+" file is allowed")
				return
			}
			limit := int64(MaxBINSize)
			if name == "definition" {
				limit = MaxDefinitionSize
			}
			staged, err := s.blobs.Stage(part, limit)
			if err != nil {
				if !iterationError(w, r, fmt.Errorf("%s: %w", name, err)) {
					internalError(w, r, err)
				}
				return
			}
			if name == "bin" {
				in.BIN, in.BINName = staged, part.FileName()
			} else {
				in.Definition, in.DefinitionName = staged, part.FileName()
			}
		case "kind", "parent", "notes":
			value, err := io.ReadAll(io.LimitReader(part, maxFieldSize+1))
			if err != nil || len(value) > maxFieldSize {
				writeError(w, http.StatusBadRequest, "invalid", name+" is too long")
				return
			}
			v := strings.TrimSpace(string(value))
			switch name {
			case "kind":
				in.Kind = v
			case "notes":
				in.Notes = v
			case "parent":
				if v == "" {
					break
				}
				n, err := strconv.Atoi(v)
				if err != nil || n < 1 {
					writeError(w, http.StatusBadRequest, "invalid", "parent must be an iteration number")
					return
				}
				in.ParentNumber = &n
			}
		default:
			writeError(w, http.StatusBadRequest, "invalid", "unknown form field "+strconv.Quote(name))
			return
		}
	}
	it, err := s.store.AddIteration(r.Context(), c.garageID, vid, in)
	if !iterationError(w, r, err) {
		writeJSON(w, http.StatusCreated, it)
	}
}

// downloadFile serves an iteration's BIN or definition, checked against
// its SHA-256 before it is sent.
func (s *Server) downloadFile(definition bool) memberHandler {
	return func(w http.ResponseWriter, r *http.Request, c caller) {
		id, ok := vehicleID(w, r)
		if !ok {
			return
		}
		n, ok := iterationNumber(w, r)
		if !ok {
			return
		}
		it, err := s.store.Iteration(r.Context(), c.garageID, id, n, nil)
		if iterationError(w, r, err) {
			return
		}
		ref := &it.BIN
		if definition {
			if it.Definition == nil {
				writeError(w, http.StatusNotFound, "not_found", "this iteration has no definition")
				return
			}
			ref = it.Definition
		}
		data, err := s.blobs.Read(ref.SHA256)
		if iterationError(w, r, err) {
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": ref.Name}))
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.Header().Set("X-Content-SHA256", ref.SHA256)
		w.Header().Set("Cache-Control", "private, no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Write(data)
	}
}
