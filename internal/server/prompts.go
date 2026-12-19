package server

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/rangertaha/mcpd/internal/engine"
)

// syncPrompts publishes every plan's prompts as MCP prompts named
// PLAN.PROMPT, plus PLAN for plans with instructions, and removes
// prompts of plans that changed or are gone.
func (h *handlers) syncPrompts(ctx context.Context) {
	plans, err := h.a.Store.SearchPlans(ctx, "", "")
	if err != nil {
		return
	}
	want := map[string]bool{}
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, p := range plans {
		spec, err := engine.Parse([]byte(p.Spec))
		if err != nil {
			continue
		}
		plan := p.Name
		if spec.Instructions != "" {
			name := plan
			want[name] = true
			h.s.AddPrompt(&mcp.Prompt{Name: name, Title: "Use plan " + plan, Description: firstLine(spec.Description, spec.Instructions)},
				func(ctx context.Context, _ *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
					s, err := h.load(ctx, plan)
					if err != nil {
						return nil, err
					}
					return message(s.Description, usage(plan, s)), nil
				})
		}
		for pn, pr := range spec.Prompts {
			name := plan + "." + pn
			want[name] = true
			args := make([]*mcp.PromptArgument, 0, len(pr.Arguments))
			for _, a := range pr.Arguments {
				args = append(args, &mcp.PromptArgument{Name: a.Name, Description: a.Description, Required: a.Required})
			}
			promptName := pn
			h.s.AddPrompt(&mcp.Prompt{Name: name, Description: pr.Description, Arguments: args},
				func(ctx context.Context, req *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
					s, err := h.load(ctx, plan)
					if err != nil {
						return nil, err
					}
					p, ok := s.Prompts[promptName]
					if !ok {
						return nil, fmt.Errorf("plan %s no longer has prompt %s", plan, promptName)
					}
					var given map[string]string
					if req != nil && req.Params != nil {
						given = req.Params.Arguments
					}
					text, err := p.Render(given)
					if err != nil {
						return nil, err
					}
					return message(p.Description, text+"\n\n"+usage(plan, s)), nil
				})
		}
	}
	var gone []string
	for n := range h.prompts {
		if !want[n] {
			gone = append(gone, n)
		}
	}
	if len(gone) > 0 {
		h.s.RemovePrompts(gone...)
	}
	h.prompts = want
}

func (h *handlers) load(ctx context.Context, plan string) (*engine.Spec, error) {
	p, err := h.a.Store.GetPlan(ctx, plan)
	if err != nil {
		return nil, err
	}
	return engine.Parse([]byte(p.Spec))
}

func message(desc, text string) *mcp.GetPromptResult {
	return &mcp.GetPromptResult{Description: desc, Messages: []*mcp.PromptMessage{{Role: "user", Content: &mcp.TextContent{Text: text}}}}
}

// usage explains how to run a plan, for agents.
func usage(plan string, s *engine.Spec) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Plan %q", plan)
	if s.Description != "" {
		fmt.Fprintf(&b, ": %s", s.Description)
	}
	b.WriteString("\n")
	if s.Instructions != "" {
		fmt.Fprintf(&b, "\n%s\n", s.Instructions)
	}
	sig := s.Signature()
	if len(sig.Inputs) > 0 {
		b.WriteString("\nInputs:\n")
		for _, n := range sortedNames(sig.Inputs) {
			in := sig.Inputs[n]
			req := "optional"
			if in.Required {
				req = "required"
			} else if in.Default != nil {
				d, _ := json.Marshal(in.Default)
				req = "default " + string(d)
			}
			fmt.Fprintf(&b, "- %s (%s, %s) %s\n", n, in.Type, req, in.Description)
		}
	}
	if len(sig.Outputs) > 0 {
		b.WriteString("\nOutputs:\n")
		for _, n := range sortedNames(sig.Outputs) {
			o := sig.Outputs[n]
			fmt.Fprintf(&b, "- %s %s %s\n", n, o.Type, o.Description)
		}
	}
	if len(sig.Context) > 0 {
		b.WriteString("\nContext it reads:\n")
		for _, c := range sig.Context {
			fmt.Fprintf(&b, "- %s.%s %s\n", c.Scope, c.Key, c.Description)
		}
	}
	fmt.Fprintf(&b, "\nRun it with plan_run {\"name\": %q, \"action\": \"plan\", \"inputs\": {...}}, then action \"apply\". "+
		"Use it in another plan as \"modules\": {\"x\": {\"plan\": %q, \"inputs\": {...}}} and read ${module.x.OUTPUT}.\n", plan, plan)
	return b.String()
}

func firstLine(ss ...string) string {
	for _, s := range ss {
		if s = strings.TrimSpace(s); s != "" {
			return strings.SplitN(s, "\n", 2)[0]
		}
	}
	return ""
}

func sortedNames[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
