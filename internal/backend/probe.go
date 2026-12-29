package backend

import (
	"context"
	"crypto/subtle"
	"errors"
	"time"

	"github.com/mikomiel/pr-guard/internal/config"
	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/forge"
	"github.com/mikomiel/pr-guard/internal/secret"
)

const probeLimit = 15 * time.Second

// ProbeRepo records the read-only probe outcome for one configured repository.
type ProbeRepo struct {
	Alias  string `json:"alias"`
	Status string `json:"status"`
}

// ProbeReport summarizes an opt-in read-only forge connectivity probe. It never
// contains tokens, forge URLs, or raw upstream response text.
type ProbeReport struct {
	Outcome      contract.Outcome `json:"outcome"`
	Forge        string           `json:"forge,omitempty"`
	WriteToken   string           `json:"write_token,omitempty"`
	Repositories []ProbeRepo      `json:"repositories,omitempty"`
	Note         string           `json:"note,omitempty"`
}

// Probe verifies read-only access to each configured repository and checks
// write_token locally when configured (without writing to the forge).
func Probe(ctx context.Context, cfg *config.Config) ProbeReport {
	if cfg == nil || cfg.Forge == nil {
		return ProbeReport{Outcome: contract.Refused, Note: "no [forge] configured"}
	}
	if len(cfg.Repositories) == 0 {
		return ProbeReport{Outcome: contract.Refused, Forge: cfg.Forge.Kind, Note: "no repositories configured"}
	}
	ctx, cancel := context.WithTimeout(ctx, min(probeLimit, getReadLimit(ctx)))
	defer cancel()
	reader, token, err := connect(ctx, cfg)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
			return ProbeReport{Outcome: contract.Canceled, Forge: cfg.Forge.Kind, Note: "probe canceled"}
		}
		return ProbeReport{Outcome: contract.Refused, Forge: cfg.Forge.Kind, Note: "cannot connect to forge"}
	}
	report := ProbeReport{Forge: cfg.Forge.Kind}
	if cfg.Forge.WriteToken != nil {
		writeToken, err := secret.Read(ctx, *cfg.Forge.WriteToken)
		switch {
		case errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled):
			return ProbeReport{Outcome: contract.Canceled, Forge: cfg.Forge.Kind, Note: "probe canceled"}
		case err != nil:
			report.WriteToken = "unreadable"
		case subtle.ConstantTimeCompare([]byte(writeToken.Reveal()), []byte(token.Reveal())) == 1:
			report.WriteToken = "same_as_read"
		default:
			report.WriteToken = "ok"
		}
	}
	prober, ok := reader.(forge.Prober)
	if !ok {
		report.Outcome = contract.Refused
		report.Note = "forge driver does not support probe"
		return report
	}
	allOK := report.WriteToken == "" || report.WriteToken == "ok"
	for _, repo := range cfg.Repositories {
		status := probeStatus(prober.Probe(ctx, repo.Repository))
		report.Repositories = append(report.Repositories, ProbeRepo{Alias: repo.Alias, Status: status})
		if status == "canceled" {
			report.Outcome = contract.Canceled
			report.Note = "probe canceled"
			return report
		}
		if status != "ok" {
			allOK = false
		}
	}
	if allOK {
		report.Outcome = contract.OK
	} else {
		report.Outcome = contract.Refused
	}
	return report
}

func probeStatus(err error) string {
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, forge.ErrUnauthorized):
		return "unauthorized"
	case errors.Is(err, forge.ErrNotPermitted):
		return "not_permitted"
	case errors.Is(err, forge.ErrNotFound):
		return "not_found"
	case errors.Is(err, forge.ErrRateLimited):
		return "rate_limited"
	case errors.Is(err, forge.ErrInvalid):
		return "invalid"
	default:
		return "unavailable"
	}
}
