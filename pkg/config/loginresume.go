package config

import (
	"fmt"

	"github.com/yarilomail/yarilo/v2/pkg/lineio"
)

// resumeStateMinSize is the smallest resume state bound that holds a snapshot
// of a session with a folder selected and nothing saved.
const resumeStateMinSize = 1 << 10

// preambleOtherFields is the room the preamble keeps for its fields besides
// the state: address, session id, user, token, the FETCH position.
const preambleOtherFields = 4 << 10

// resumeStateMaxSize is the largest resume state whose base64 form (4 bytes
// for 3), with the other preamble fields, fits in the preamble line the
// backend reads.
const resumeStateMaxSize = (lineio.MaxInternal - preambleOtherFields) / 4 * 3

// checkLoginResume refuses resume settings that leave a resume no attempt, or
// a state that cannot reach the backend; each rule names both keys. The window
// rules hold while the session survival of IMAP, POP3 or ManageSieve is on.
func checkLoginResume(c *Config) error {
	l := c.Login
	w, ut := l.BackendResumeWindow, l.BackendUserTimeout
	if !c.Protocol.IMAP.SessionSurvival.Enabled && !c.Protocol.POP3.SessionSurvival.Enabled &&
		!c.Protocol.ManageSieve.SessionSurvival.Enabled {
		w = 0
	}
	touch := c.BackendRegister.ReadinessTouchInterval
	i := c.IMAPLoginService
	directed := i.BackendAddr == "" && i.DirectorAddr != ""
	size, popSize := c.Protocol.IMAP.ResumeStateMaxSize, c.Protocol.POP3.ResumeStateMaxSize
	switch {
	case w > 0 && l.BackendLeaveWait >= w:
		return fmt.Errorf("config: login.backend_leave_wait %d must stay below login.backend_resume_window %d, or a session that leaves a removed backend has no resume left",
			l.BackendLeaveWait, w)
	case w > 0 && ut > 0 && touch+ut >= w:
		return fmt.Errorf("config: backend_register.readiness_touch_interval %d plus login.backend_user_timeout %d must stay below login.backend_resume_window %d, or a resume that reaches a backend gone again has no attempt left",
			touch, ut, w)
	case w > 0 && directed && w < c.DirectorService.BackendExpire+touch:
		return fmt.Errorf("config: login.backend_resume_window %d must be at least director_service.backend_expire %d plus backend_register.readiness_touch_interval %d, or no LOOKUP falls after the director drops a gone backend",
			w, c.DirectorService.BackendExpire, touch)
	case size < resumeStateMinSize || size > resumeStateMaxSize:
		return fmt.Errorf("config: protocol.imap.imap_resume_state_max_size %d must be from %d to %d, or a session state does not fit or the preamble that carries it is over its line",
			size, resumeStateMinSize, resumeStateMaxSize)
	case popSize < resumeStateMinSize || popSize > resumeStateMaxSize:
		return fmt.Errorf("config: protocol.pop3.pop3_resume_state_max_size %d must be from %d to %d, or a listing does not fit or the preamble that carries it is over its line",
			popSize, resumeStateMinSize, resumeStateMaxSize)
	}
	return nil
}
