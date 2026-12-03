package config

import "strings"

// LLMReplayConfig is execution.llm.replay: record every model call's output, or
// serve recorded outputs instead of calling the model, so a run can be repeated
// exactly (ADR-0195 D8 item 3 as amended by the owner on 3 Dec 2026; ENG-3423).
// A hosted model is not bit-for-bit repeatable even at temperature 0; recorded
// outputs are.
//
// Default off. Record writes one JSON file per call into Dir (prompts and replies
// in full, so treat the directory like the run trace's: it holds real data).
// Replay reads a directory a recording run wrote; a call it holds no recording
// for is refused and the first divergence is logged (llm_replay_divergence).
type LLMReplayConfig struct {
	// Mode is "off" (or empty), "record" or "replay".
	Mode string `json:"mode,omitempty"`
	// Dir is the recordings directory. Required when Mode is record or replay;
	// use one directory per recorded run.
	Dir string `json:"dir,omitempty"`
}

// Active is the normalised mode, "" when off.
func (c LLMReplayConfig) Active() string {
	m := strings.ToLower(strings.TrimSpace(c.Mode))
	if m == "off" {
		return ""
	}
	return m
}

func (c LLMReplayConfig) validate() []string {
	var errs []string
	switch m := c.Active(); m {
	case "":
	case "record", "replay":
		if strings.TrimSpace(c.Dir) == "" {
			errs = append(errs, "execution.llm.replay.dir is required when execution.llm.replay.mode is "+m)
		}
	default:
		errs = append(errs, "execution.llm.replay.mode "+c.Mode+" must be off, record or replay")
	}
	return errs
}
