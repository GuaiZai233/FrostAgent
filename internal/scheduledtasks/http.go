package scheduledtasks

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const maxRequestBytes = 128 << 10

func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.URL.Path == Path {
		switch r.Method {
		case http.MethodGet:
			v, err := s.List(r.Context())
			s.respond(w, http.StatusOK, v, err)
		case http.MethodPost:
			draft, err := readDraft(w, r)
			if err != nil {
				s.respond(w, 0, nil, err)
				return
			}
			if draft.ID != "" || draft.Revision != 0 {
				s.respond(w, 0, nil, invalid("id and revision are assigned by the server"))
				return
			}
			v, err := s.Create(r.Context(), draft)
			s.respond(w, http.StatusCreated, v, err)
		default:
			methodNotAllowed(w, "GET, POST")
		}
		return
	}
	suffix, ok := strings.CutPrefix(r.URL.Path, Path+"/")
	if !ok || len(suffix) > 300 {
		s.respond(w, 0, nil, ErrNotFound)
		return
	}
	parts := strings.Split(suffix, "/")
	id := parts[0]
	if id == "tools" || id == "times" {
		if len(parts) != 1 {
			s.respond(w, 0, nil, ErrNotFound)
			return
		}
		if r.Method != http.MethodGet {
			methodNotAllowed(w, "GET")
			return
		}
		if id == "tools" {
			s.respond(w, http.StatusOK, s.toolOptions(), nil)
		} else {
			v, err := s.times(r.URL.RawQuery)
			s.respond(w, http.StatusOK, v, err)
		}
		return
	}
	if !validRouteID(id) {
		s.respond(w, 0, nil, ErrNotFound)
		return
	}
	switch {
	case len(parts) == 1:
		switch r.Method {
		case http.MethodPut:
			draft, err := readDraft(w, r)
			if err != nil {
				s.respond(w, 0, nil, err)
				return
			}
			v, err := s.Update(r.Context(), id, draft)
			s.respond(w, http.StatusOK, v, err)
		case http.MethodDelete:
			revision, err := strconv.ParseInt(r.URL.Query().Get("revision"), 10, 64)
			if err != nil || revision <= 0 {
				s.respond(w, 0, nil, invalid("revision must be a positive integer"))
				return
			}
			s.respond(w, http.StatusNoContent, nil, s.Delete(r.Context(), id, revision))
		default:
			methodNotAllowed(w, "PUT, DELETE")
		}
	case len(parts) == 2 && parts[1] == "runs":
		if r.Method != http.MethodGet {
			methodNotAllowed(w, "GET")
			return
		}
		before, err := historyCursor(r.URL.RawQuery)
		if err != nil {
			s.respond(w, 0, nil, err)
			return
		}
		v, err := s.listRuns(r.Context(), id, before)
		s.respond(w, http.StatusOK, v, err)
	case len(parts) == 2 && parts[1] == "preview":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, "POST")
			return
		}
		v, err := s.Preview(r.Context(), id)
		s.respond(w, http.StatusOK, v, err)
	case len(parts) == 4 && parts[1] == "runs" && validRouteID(parts[2]) && parts[3] == "resend":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, "POST")
			return
		}
		v, err := s.Resend(r.Context(), id, parts[2])
		s.respond(w, http.StatusOK, v, err)
	default:
		s.respond(w, 0, nil, ErrNotFound)
	}
}

func validRouteID(id string) bool { return id != "" && validText(id, 128, false) }

func readDraft(w http.ResponseWriter, r *http.Request) (Task, error) {
	body := http.MaxBytesReader(w, r.Body, maxRequestBytes)
	defer body.Close()
	d := json.NewDecoder(body)
	d.DisallowUnknownFields()
	var draft *Task
	if err := d.Decode(&draft); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return Task{}, err
		}
		return Task{}, invalid("invalid task JSON: " + boundedMetadata(err.Error()))
	}
	if draft == nil {
		return Task{}, invalid("expected a task JSON object")
	}
	if err := d.Decode(new(any)); err != io.EOF {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return Task{}, err
		}
		return Task{}, invalid("expected a single task JSON object")
	}
	return *draft, nil
}

func (s *Service) times(query string) ([]time.Time, error) {
	if len(query) > 2048 {
		return nil, invalid("cron and timezone query is too large")
	}
	values, err := url.ParseQuery(query)
	if err != nil || len(values) != 2 || len(values["cron"]) != 1 || len(values["timezone"]) != 1 {
		return nil, invalid("provide exactly one cron and one timezone")
	}
	loc, err := loadZone(values.Get("timezone"))
	if err != nil {
		return nil, err
	}
	sc, err := parseCron(values.Get("cron"), loc)
	if err != nil {
		return nil, err
	}
	at := s.now()
	times := make([]time.Time, 0, 3)
	for range 3 {
		next := sc.next(at)
		if next == nil {
			return nil, invalid("cron does not have three upcoming occurrences")
		}
		at = *next
		times = append(times, at.In(loc))
	}
	return times, nil
}

func historyCursor(query string) (*time.Time, error) {
	if query == "" {
		return nil, nil
	}
	if len(query) > 128 {
		return nil, invalid("before cursor is too large")
	}
	values, err := url.ParseQuery(query)
	if err != nil || len(values) != 1 || len(values["before"]) != 1 {
		return nil, invalid("expected a single before cursor")
	}
	before, err := time.Parse(time.RFC3339Nano, values.Get("before"))
	if err != nil {
		return nil, invalid("before must be an ISO timestamp from a run")
	}
	return &before, nil
}

func (s *Service) respond(w http.ResponseWriter, status int, v any, err error) {
	if err == nil {
		writeResponse(w, status, v)
		return
	}
	var tooLarge *http.MaxBytesError
	message := err.Error()
	switch {
	case errors.As(err, &tooLarge):
		status, message = http.StatusRequestEntityTooLarge, "task body is too large"
	case errors.Is(err, ErrInvalid):
		status = http.StatusBadRequest
	case errors.Is(err, ErrNotFound):
		status = http.StatusNotFound
	case errors.Is(err, ErrConflict):
		writeResponse(w, http.StatusConflict, map[string]string{"error": message, "code": "task_conflict"})
		return
	case errors.Is(err, ErrBusy):
		status = http.StatusTooManyRequests
	case errors.Is(err, ErrUnavailable):
		status = http.StatusServiceUnavailable
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		status = http.StatusRequestTimeout
	default:
		status, message = http.StatusInternalServerError, "scheduled task request failed"
		s.report(err)
	}
	writeResponse(w, status, map[string]string{"error": message})
}

func methodNotAllowed(w http.ResponseWriter, allow string) {
	w.Header().Set("Allow", allow)
	writeResponse(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
}

func writeResponse(w http.ResponseWriter, status int, data any) {
	if status == http.StatusNoContent {
		w.WriteHeader(status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}
