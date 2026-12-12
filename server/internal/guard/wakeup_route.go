package guard

import (
	"context"
	"fmt"
	"os"
	"strings"
)

const wakeupRouteLine = `status-check wakeups run on a cheap agent: add --agent-id <cheap agent id>, or start a line of the instruction with "Judgment: <why this needs the creating agent>"`

// wakeupRoute checks where a wakeup will run. A wakeup runs on the agent named
// by --agent-id, else on the agent that creates it. The policy lists the agents
// that may run a status check (Targets); any other agent needs a "Judgment:"
// line in the instruction that says why. An empty Targets list disables the
// check. A pass falls through to the member-wait check.
func (e *Engine) wakeupRoute(ctx context.Context, pl *Plugin, args []string) (decision, error) {
	if len(pl.Targets) == 0 {
		return e.wakeupShadow(ctx, args)
	}
	flags, pos := wakeupSpec.scan(args)
	if len(pos) < 3 {
		return pass(args), nil
	}
	verb := pos[2]
	agentFlag, _ := find(flags, "agent-id")
	target := strings.TrimSpace(agentFlag.value)
	// An update that leaves the agent alone does not move the wakeup.
	if verb == "update" && target == "" {
		return e.wakeupShadow(ctx, args)
	}
	if target == "" {
		target = e.Agent
	}
	if contains(pl.Targets, target) {
		return e.wakeupShadow(ctx, args)
	}

	d := decision{kind: KindPass, args: args, sub: strings.Join(pos[:3], " ")}
	if len(pos) > 3 {
		d.issue = pos[3]
	}
	var unreadable error
	for _, name := range []string{"instruction", "instruction-file"} {
		f, ok := find(flags, name)
		if !ok {
			continue
		}
		text := f.value
		if name == "instruction-file" {
			b, err := os.ReadFile(f.value)
			if err != nil {
				unreadable = err
				continue
			}
			text = string(b)
		}
		if hasJudgment(text) {
			return e.wakeupShadow(ctx, args)
		}
	}
	if unreadable != nil {
		d.kind, d.note = KindPluginError, "instruction file unreadable, route not checked: "+firstLine(unreadable.Error(), 200)
		return d, nil
	}

	who := target
	if who == "" {
		who = "unknown agent"
	}
	if pl.Action == ActionDeny {
		line := wakeupRouteLine
		if pl.Message != "" {
			line = pl.Message
		}
		return refuse(2, "%s", line), nil
	}
	d.kind = KindShadowHit
	d.note = fmt.Sprintf("status-check wakeup would run on %s, which is not a routing target", who)
	return d, nil
}

// hasJudgment reports whether a line starts with "Judgment:" and a reason.
func hasJudgment(text string) bool {
	for _, l := range strings.Split(text, "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimRight(l, "\r"), "Judgment:"); ok && strings.TrimSpace(rest) != "" {
			return true
		}
	}
	return false
}

// RoutesWakeups reports whether the policy holds a wakeup-route plugin with
// targets. Only then does `multica issue wakeup create|update` call the guard
// itself, so a policy without the check changes nothing for that command.
func (p *Policy) RoutesWakeups() bool {
	if p == nil {
		return false
	}
	for _, pl := range p.Plugins {
		if pl.Builtin == "wakeup-route" && len(pl.Targets) > 0 && pl.Action != ActionPass {
			return true
		}
	}
	for _, l := range p.Layers {
		for _, pl := range l.Plugins {
			if pl.Builtin == "wakeup-route" && len(pl.Targets) > 0 && pl.Action != ActionPass {
				return true
			}
		}
	}
	return false
}
