package tools

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/appgrant"
	"github.com/denn-gubsky/loomcycle/internal/config"
)

// AppCall is a workspace program's call while it runs (RFC IO): the grant it
// is held to and what appgrant.Check decided for it. ExecuteApp puts it on the
// call's ctx, so a tool that makes a call of its own in-process (File import
// reaching Document, a Calc reference reaching Memory) holds that call to the
// same grant, and a tool that must act on a Decision flag can read it.
type AppCall struct {
	// Grant is the program's grant: the run's app grant as the binding holds it.
	Grant appgrant.Grant
	// Tool is the tool the program called.
	Tool string
	// Decision is Check's answer for that call, on the input the tool runs with.
	Decision appgrant.Decision
}

type ctxKeyAppCall struct{}

// WithAppCall marks ctx as carrying a program's call.
func WithAppCall(ctx context.Context, c *AppCall) context.Context {
	return context.WithValue(ctx, ctxKeyAppCall{}, c)
}

// AppCallOf returns the program's call ctx carries, if any. A model's call,
// and every off-run call, carries none.
func AppCallOf(ctx context.Context) (*AppCall, bool) {
	c, ok := ctx.Value(ctxKeyAppCall{}).(*AppCall)
	return c, ok && c != nil
}

// AppGrantOf is the part of an app grant a call is checked against. A grant
// has a model budget only when it bounds tokens: a budget of nothing spends
// nothing.
func AppGrantOf(a *config.AgentWorkspaceApp) appgrant.Grant {
	if a == nil {
		return appgrant.Grant{}
	}
	return appgrant.Grant{Tools: a.Tools, Scopes: a.Scopes, ModelBudget: a.ModelBudget != nil && a.ModelBudget.Tokens > 0}
}

// AppNestedRefusal holds a call a tool makes in-process for a program's call
// (RFC IO Amendment 1 §4) to the program's grant: input is the call as the
// named tool would take it. Outside a program's call nothing is refused. The
// runtime's own follow-up writes (tagging an import untrusted, recording its
// provenance) are not asked here: they are not the program's choice, and
// refusing them would drop a security mark.
func AppNestedRefusal(ctx context.Context, tool string, input json.RawMessage) (Result, bool) {
	c, ok := AppCallOf(ctx)
	if !ok {
		return Result{}, false
	}
	if d := appgrant.Check(c.Grant, tool, input); d.Refusal != nil {
		return AppRefusal(d.Refusal), true
	}
	return Result{}, false
}

// AppRefusal is a named refusal of a program's call, as a failed tool result
// whose text is {"code", "error"}: a client library maps the code to a typed
// error.
func AppRefusal(e *appgrant.Error) Result {
	cat := CategoryPermission
	if e.Code == appgrant.RefuseInputInvalid || e.Code == appgrant.RefuseSQLUnclassifiable {
		cat = CategoryValidation
	}
	return aclRefusalResult(aclRefusal{Code: e.Code, Error: e.Error()},
		&ErrorInfo{Category: cat, Description: e.Error()})
}

// ExecuteApp runs a workspace program's call (RFC IO §4.3) in this run's
// dispatcher. It differs from Execute on purpose:
//
//   - The grant comes first: §6's refusals and the argument rules
//     (appgrant.Check), before anything of the run is read.
//   - Only the run's builtin tools: no fallback (an MCP tool, a client tool,
//     a lazily resolved server is never reached through it), and a tool the
//     run's policy does not hold now — the live ACL re-read per call — is
//     refused, as is a call its tool mode refuses.
//   - No repeat guard and no help hints: a program sending failing calls
//     must not stop its own run, nor make the model's calls read as repeats
//     (RFC IO Amendment 1 §9).
//   - A plain File extract runs with ocr never (Decision.ForceOCRNever).
//   - The call's ctx carries the AppCall, so nested calls are held to it.
//
// The run's tool-use hooks wrap it (loop.LiveRun.Call): a hook's rewrite is
// judged here, since ExecuteApp checks the input it is given.
func (d *Dispatcher) ExecuteApp(ctx context.Context, grant appgrant.Grant, name string, input json.RawMessage) Result {
	res, _ := d.observed(ctx, name, input, func(ctx context.Context, name string, input json.RawMessage) (Result, error) {
		return d.executeApp(ctx, grant, name, input)
	})
	return res
}

func (d *Dispatcher) executeApp(ctx context.Context, grant appgrant.Grant, name string, input json.RawMessage) (Result, error) {
	dec := appgrant.Check(grant, name, input)
	if dec.Refusal != nil {
		return AppRefusal(dec.Refusal), nil
	}
	if dec.ForceOCRNever {
		rewritten, err := withOCRNever(input)
		if err != nil {
			return AppRefusal(&appgrant.Error{Code: appgrant.RefuseInputInvalid, Detail: name + ": " + err.Error()}), nil
		}
		// Judged again on what the tool will read: the rewrite collapses
		// repeated keys, which a tool and the first check might have read
		// differently.
		if dec = appgrant.Check(grant, name, rewritten); dec.Refusal != nil {
			return AppRefusal(dec.Refusal), nil
		}
		input = rewritten
	}
	t, ok := d.tools[name]
	if !ok {
		return toolNotFound(name), nil
	}
	if _, external := t.(MetricLabeler); external {
		// An MCP tool labels its metric by server; it is never a builtin,
		// whatever name it registered under.
		return AppRefusal(&appgrant.Error{Code: appgrant.RefuseToolUnsupported, Detail: name + " is not a builtin tool"}), nil
	}
	if !slices.Contains(PolicyOf(ctx).Tools, name) {
		return AppRefusal(&appgrant.Error{Code: appgrant.RefuseToolNotGranted, Detail: "the run no longer holds " + name}), nil
	}
	if r, refused := liveToolRefusal(ctx, name); refused {
		return r, nil
	}
	if r, refused := d.refuseToolMode(name, input); refused {
		return r, nil
	}
	ctx = WithAppCall(ctx, &AppCall{Grant: grant, Tool: name, Decision: dec})
	res, goErr := d.runTool(ctx, t, name, input)
	return d.finishResult(ctx, name, input, res), goErr
}

// withOCRNever is input with ocr set to never, and every other spelling of
// the key dropped: the tool decodes keys whatever their case, so a second
// spelling could carry another value past the rewrite.
func withOCRNever(input json.RawMessage) (json.RawMessage, error) {
	m := map[string]json.RawMessage{}
	if len(strings.TrimSpace(string(input))) > 0 {
		if err := json.Unmarshal(input, &m); err != nil {
			return nil, err
		}
	}
	for k := range m {
		if strings.EqualFold(k, "ocr") {
			delete(m, k)
		}
	}
	m["ocr"] = json.RawMessage(`"never"`)
	return json.Marshal(m)
}
