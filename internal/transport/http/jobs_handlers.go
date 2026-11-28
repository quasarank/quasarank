package httpserver

import (
	"net/http"
	"strings"

	"github.com/quasarank/quasarank/internal/app/jobs"
)

func (s *Server) handleListJobs(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseOptionalUUIDQuery(w, r, "project_id")
	if !ok {
		return
	}
	limit, _, ok := parseOptionalIntQuery(w, r, "limit")
	if !ok {
		return
	}
	offset, _, ok := parseOptionalIntQuery(w, r, "offset")
	if !ok {
		return
	}

	q := r.URL.Query()
	filter := jobs.ListJobsFilter{
		ProjectID: projectID,
		JobType:   strings.TrimSpace(q.Get("job_type")),
		Status:    jobs.Status(strings.TrimSpace(q.Get("status"))),
		Limit:     limit,
		Offset:    offset,
	}

	list, total, err := s.jobsRepo.ListJobs(r.Context(), filter)
	if err != nil {
		s.handleDomainError(w, r, err)
		return
	}
	if list == nil {
		list = []jobs.Job{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"jobs":  list,
		"total": total,
	})
}

func (s *Server) handleGetJob(w http.ResponseWriter, r *http.Request) {
	jobID, ok := parseUUIDParam(w, r, "jobId")
	if !ok {
		return
	}

	job, steps, err := s.jobsRepo.GetJobWithSteps(r.Context(), jobID)
	if err != nil {
		s.handleDomainError(w, r, err)
		return
	}
	if steps == nil {
		steps = []jobs.JobStep{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"job":   job,
		"steps": steps,
	})
}

func (s *Server) handleCancelJob(w http.ResponseWriter, r *http.Request) {
	jobID, ok := parseUUIDParam(w, r, "jobId")
	if !ok {
		return
	}
	if err := decodeJSONBody(w, r, nil); err != nil {
		return
	}

	job, err := s.jobsEngine.Cancel(r.Context(), jobID)
	if err != nil {
		s.handleDomainError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"job": job,
	})
}

func (s *Server) handleRetryJob(w http.ResponseWriter, r *http.Request) {
	jobID, ok := parseUUIDParam(w, r, "jobId")
	if !ok {
		return
	}
	if err := decodeJSONBody(w, r, nil); err != nil {
		return
	}

	job, err := s.jobsEngine.Retry(r.Context(), jobID)
	if err != nil {
		s.handleDomainError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"job": job,
	})
}

func (s *Server) handleListSchedules(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseOptionalUUIDQuery(w, r, "project_id")
	if !ok {
		return
	}
	enabled, ok := parseOptionalBoolQuery(w, r, "enabled")
	if !ok {
		return
	}

	list, err := s.jobsRepo.ListSchedules(r.Context(), jobs.ListSchedulesFilter{
		ProjectID: projectID,
		Enabled:   enabled,
	})
	if err != nil {
		s.handleDomainError(w, r, err)
		return
	}
	if list == nil {
		list = []jobs.Schedule{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"schedules": list,
	})
}

func (s *Server) handleCreateSchedule(w http.ResponseWriter, r *http.Request) {
	var in jobs.CreateScheduleInput
	if err := decodeJSONBody(w, r, &in); err != nil {
		return
	}

	sched, err := s.jobsRepo.CreateSchedule(r.Context(), in)
	if err != nil {
		s.handleDomainError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"schedule": sched,
	})
}

func (s *Server) handleUpdateSchedule(w http.ResponseWriter, r *http.Request) {
	scheduleID, ok := parseUUIDParam(w, r, "scheduleId")
	if !ok {
		return
	}

	var patch jobs.UpdateScheduleInput
	if err := decodeJSONBody(w, r, &patch); err != nil {
		return
	}

	sched, err := s.jobsRepo.UpdateSchedule(r.Context(), scheduleID, patch)
	if err != nil {
		s.handleDomainError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"schedule": sched,
	})
}

func (s *Server) handleDeleteSchedule(w http.ResponseWriter, r *http.Request) {
	scheduleID, ok := parseUUIDParam(w, r, "scheduleId")
	if !ok {
		return
	}

	if err := s.jobsRepo.DeleteSchedule(r.Context(), scheduleID); err != nil {
		s.handleDomainError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"deleted": true,
		"id":      scheduleID.String(),
	})
}

func (s *Server) handleTriggerSchedule(w http.ResponseWriter, r *http.Request) {
	scheduleID, ok := parseUUIDParam(w, r, "scheduleId")
	if !ok {
		return
	}
	if err := decodeJSONBody(w, r, nil); err != nil {
		return
	}

	job, err := s.jobsEngine.TriggerSchedule(r.Context(), scheduleID)
	if err != nil {
		s.handleDomainError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"job": job,
	})
}

func (s *Server) handleCronTick(w http.ResponseWriter, r *http.Request) {
	if err := decodeJSONBody(w, r, nil); err != nil {
		return
	}

	watchdogReport, err := s.jobsEngine.RunWatchdogOnce(r.Context())
	if err != nil {
		s.handleDomainError(w, r, err)
		return
	}
	schedulerReport, err := s.jobsEngine.RunSchedulerTickOnce(r.Context())
	if err != nil {
		s.handleDomainError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"watchdog":  watchdogReport,
		"scheduler": schedulerReport,
	})
}
