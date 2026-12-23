package sieve

import (
	"bytes"
	"context"
	"errors"
	"strings"

	gosieve "github.com/foxcpp/go-sieve"

	"github.com/yarilomail/yarilo/v2/pkg/config"
)

// WriteRules are what a user script must pass before it is stored. ManageSieve
// PUTSCRIPT and the backend API both call Check, so the two cannot drift.
type WriteRules struct {
	Store        ScriptStore
	Quota        Quota
	Extensions   ExtensionSet
	MaxRedirects int
}

// RulesFrom are the rules of the sieve section for a user's scripts in st.
func RulesFrom(c config.SieveConfig, st ScriptStore) WriteRules {
	return WriteRules{
		Store:        st,
		Quota:        Quota{MaxSize: c.MaxScriptSize, MaxScripts: c.MaxScripts, MaxStorage: c.MaxStorage},
		Extensions:   UserExtensions(c),
		MaxRedirects: c.MaxRedirects,
	}
}

// CheckStep names the rule a script failed.
type CheckStep int

const (
	StepName CheckStep = iota + 1
	StepReserved
	StepQuota
	StepCompile
	StepForbidden
	StepRedirect
)

// CheckError is a script refused by a rule; any other error from Check is the
// server's own.
type CheckError struct {
	Step CheckStep
	// Quota is set for StepQuota.
	Quota *QuotaExceededError
	// Text is the compiler's, the extension check's or the redirect check's.
	Text string
}

func (e *CheckError) Error() string {
	switch e.Step {
	case StepName:
		return "invalid script name"
	case StepReserved:
		return "script name is reserved"
	case StepQuota:
		return e.Quota.Error()
	default:
		return e.Text
	}
}

// Check runs the rules in order: name, reserved name, quota for the new size,
// compile with the user's extensions, the extension check, the redirect count.
func (r WriteRules) Check(ctx context.Context, username, homeDir, name string, src []byte) error {
	if !ValidScriptName(name) {
		return &CheckError{Step: StepName}
	}
	if name == r.Store.DefaultScriptName() {
		return &CheckError{Step: StepReserved}
	}
	err := CheckQuota(ctx, r.Store, username, homeDir, name, len(src), r.Quota)
	var qe *QuotaExceededError
	switch {
	case errors.As(err, &qe):
		return &CheckError{Step: StepQuota, Quota: qe}
	case err != nil:
		return err
	}
	compiled, err := gosieve.Load(bytes.NewReader(src), CompileOptions(r.Extensions))
	if err != nil {
		return &CheckError{Step: StepCompile, Text: strings.TrimSpace(err.Error())}
	}
	if err := CheckExtensions(compiled, r.Extensions); err != nil {
		return &CheckError{Step: StepForbidden, Text: err.Error()}
	}
	if err := CheckRedirects(src, r.MaxRedirects); err != nil {
		return &CheckError{Step: StepRedirect, Text: err.Error()}
	}
	return nil
}
