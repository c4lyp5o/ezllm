package translate

import (
	"regexp"
	"strconv"
)

// Claude request-surface facts the Messages encoder needs. Current models
// reject parameters older ones accept, so a translated body must follow the
// model it is going to. The id is matched wherever a provider puts it
// (anthropic/claude-sonnet-5.5, us.anthropic.claude-opus-4-8,
// claude-haiku-5-5[1m]); an id that is not a recognizable Claude model gets
// no adjustment at all.

var claudeModelID = regexp.MustCompile(`claude-(opus|sonnet|haiku|fable|mythos)-(\d+)(?:[-.](\d{1,2}))?(?:[^0-9]|$)`)

type claudeModel struct {
	family       string
	major, minor int
}

func parseClaudeModel(id string) (claudeModel, bool) {
	m := claudeModelID.FindStringSubmatch(id)
	if m == nil {
		return claudeModel{}, false
	}
	c := claudeModel{family: m[1]}
	c.major, _ = strconv.Atoi(m[2])
	if m[3] != "" {
		c.minor, _ = strconv.Atoi(m[3])
	}
	return c, true
}

func (c claudeModel) atLeast(major, minor int) bool {
	return c.major > major || c.major == major && c.minor >= minor
}

// frontier reports the Fable and Mythos tiers, whose surface leads the rest.
func (c claudeModel) frontier() bool { return c.family == "fable" || c.family == "mythos" }

// rejectsSampling: temperature and top_p are a 400 (or accept only their
// defaults) on Opus 4.7 and later, every 5.x model, Fable and Mythos.
func (c claudeModel) rejectsSampling() bool {
	if c.frontier() {
		return true
	}
	if c.family == "opus" && c.atLeast(4, 7) {
		return true
	}
	return c.major >= 5
}

// rejectsForcedTools: tool_choice any/tool is a 400 on Fable 5.1, Mythos 5.1,
// Opus 5.5 and Sonnet 5.5 (and, by the same line, their successors).
func (c claudeModel) rejectsForcedTools() bool {
	switch c.family {
	case "fable", "mythos":
		return c.atLeast(5, 1)
	case "opus", "sonnet":
		return c.atLeast(5, 5)
	}
	return false
}

// effortOrder is the Messages API's output_config.effort scale, lowest first.
var effortOrder = []string{"low", "medium", "high", "xhigh", "max"}

// effortLevels are the output_config.effort values the model accepts, per the
// effort page of the Claude docs: every level on Fable, Mythos, Opus 4.7+,
// Sonnet 5+ and Haiku 5.5+; no xhigh on Opus 4.6 and Sonnet 4.6; neither xhigh
// nor max on Opus 4.5. nil: the model has no effort parameter.
func (c claudeModel) effortLevels() map[string]bool {
	all := map[string]bool{"low": true, "medium": true, "high": true, "xhigh": true, "max": true}
	switch {
	case c.frontier(),
		c.family == "opus" && c.atLeast(4, 7),
		c.family == "sonnet" && c.atLeast(5, 0),
		c.family == "haiku" && c.atLeast(5, 5):
		return all
	case c.family == "opus" && c.major == 4 && c.minor == 6, c.family == "sonnet" && c.major == 4 && c.minor == 6:
		delete(all, "xhigh")
		return all
	case c.family == "opus" && c.major == 4 && c.minor == 5:
		delete(all, "xhigh")
		delete(all, "max")
		return all
	}
	return nil
}

// messagesEffort maps a chat or Responses reasoning effort onto the model's
// output_config.effort: minimal and none become low (the API's floor), and a
// level the model lacks becomes the highest it has below it, as Claude Code
// does. "" means send none, so the model's default applies.
func (c claudeModel) messagesEffort(effort string) string {
	levels := c.effortLevels()
	if levels == nil {
		return ""
	}
	if effort == "minimal" || effort == "none" {
		effort = "low"
	}
	at := -1
	for i, e := range effortOrder {
		if e == effort {
			at = i
		}
	}
	for ; at >= 0; at-- {
		if levels[effortOrder[at]] {
			return effortOrder[at]
		}
	}
	return ""
}

// thinksByDefault: the model runs adaptive thinking when the request names
// none, so asking for a summarized display changes visibility only. On
// Opus 4.7/4.8 and the 4.6 models a thinking parameter would turn it on.
func (c claudeModel) thinksByDefault() bool {
	return c.frontier() || c.major >= 5
}
