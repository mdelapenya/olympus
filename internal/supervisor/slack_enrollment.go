package supervisor

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"

	reconpolicy "github.com/mdelapenya/olympus/internal/supervisor/policy"
)

var slackRosterID = regexp.MustCompile(`^[UWB][A-Z0-9]+$`)

func (cfg mentionConfig) validate(p Policy) reconpolicy.Reason {
	if !p.GuestAPI {
		return reconpolicy.MemberPolicyInvalid
	}
	if cfg.Since == "" {
		return reconpolicy.MentionSinceMissing
	}
	at := slackTime(cfg.Since)
	if at.IsZero() {
		return reconpolicy.MentionSinceInvalid
	}
	if at.Before(p.Since) {
		return reconpolicy.MentionSinceBeforeEnrollment
	}
	for _, sender := range cfg.Senders {
		if !slackRosterID.MatchString(sender) || sender == p.Bot {
			return reconpolicy.MemberPolicyInvalid
		}
	}
	return ""
}

func readMentionConfig(dir string, p Policy) (mentionConfig, error) {
	var cfg mentionConfig
	reason := reconpolicy.MemberPolicyUnreadable
	err := readPrivate(filepath.Join(dir, "mentions.json"), &cfg)
	switch {
	case os.IsNotExist(err):
		reason = reconpolicy.MemberPolicyMissing
	case err == invalid:
		reason = reconpolicy.MemberPolicyInvalid
	case err == nil:
		reason = cfg.validate(p)
	}
	if reason != "" {
		return mentionConfig{}, fmt.Errorf("%w: %s", badHandoff, reason)
	}
	return cfg, nil
}
