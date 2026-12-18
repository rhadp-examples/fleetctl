package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/rhadp/fleetctl/internal/apierr"
	"github.com/sirupsen/logrus"
	"github.com/txsvc/apikit"
)

// serverName is the name initialize answers.
const serverName = "fleetd"

// Config is what the MCP server takes from the fleet service.
type Config struct {
	// API is the fleet service's own HTTP handler. Every tool sends its
	// action's REST request to it, in process, with the caller's
	// credential.
	API http.Handler
	// DB is the database the credential of each request to /mcp is checked
	// against.
	DB *apikit.DB
	// Version is the version initialize answers.
	Version string
	// Actions are the actions of the other parts of the fleet service, each
	// offered as a tool beside the package's own, under the same rules:
	// authentication, the argument check, the confirm rule, the refusals and
	// the audit log of its REST request.
	Actions []Action
	// Commands are the names of the tools of fleetctl's commands, as
	// FleetctlCommands gives them; every tool needs a command offered as it.
	// Nil stands for FleetctlCommands().
	Commands []string
}

// NewHandler returns the handler of /mcp: the Model Context Protocol over
// streamable HTTP, stateless and with JSON responses, offering a tool for
// each action, the package's own and cfg.Actions. Every request needs a
// valid bearer credential, checked before the protocol is: none or an
// unknown one is answered 401 unauthenticated, a blocked user's 403
// forbidden, with the error envelope. A tool whose name is registered twice,
// or that has no fleetctl command of its name, is an error naming it, and
// there is no handler.
func NewHandler(cfg Config) (http.Handler, error) {
	all := append(actions(), cfg.Actions...)
	commands := cfg.Commands
	if commands == nil {
		commands = FleetctlCommands()
	}
	if err := checkActions(all, commands); err != nil {
		return nil, fmt.Errorf("registering MCP tools: %w", err)
	}
	server := mcp.NewServer(&mcp.Implementation{Name: serverName, Version: cfg.Version}, nil)
	for _, a := range all {
		server.AddTool(a.tool(), a.handle(cfg.API))
	}
	streamable := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{
		Stateless:    true,
		JSONResponse: true,
		// The local TLS proxy forwards the client's Host to the fleet
		// service on the loopback interface, which the SDK's protection
		// against DNS rebinding would refuse. Every request carries a bearer
		// credential, checked below, which a rebinding page does not hold.
		DisableLocalhostProtection: true,
		// A tool that waits stops when its caller goes away: the context of
		// its call ends with the HTTP request that carries it.
		PropagateRequestCancellation: true,
	})
	return &authenticated{validate: credentialCheck(cfg.DB), next: streamable}, nil
}

// credentialCheck checks the Authorization header of a request against db
// with apikit, as the REST API does.
func credentialCheck(db *apikit.DB) func(context.Context, string) error {
	return func(ctx context.Context, header string) error {
		_, err := apikit.ValidateCredential(ctx, db, header)
		return err
	}
}

// authenticated passes a request on to next only when validate accepts the
// bearer credential of its Authorization header, and answers it with the
// error envelope otherwise, as the REST API does.
type authenticated struct {
	validate func(ctx context.Context, header string) error
	next     http.Handler
}

func (h *authenticated) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	header := r.Header.Get("Authorization")
	token, isBearer := strings.CutPrefix(header, "Bearer ")
	switch {
	case header == "":
		refuse(w, http.StatusUnauthorized, "missing authorization header")
		return
	case !isBearer:
		refuse(w, http.StatusUnauthorized, "invalid authorization header format")
		return
	case token == "":
		refuse(w, http.StatusUnauthorized, "missing token")
		return
	}
	if err := h.validate(r.Context(), header); err != nil {
		var authErr *apikit.AuthError
		if errors.As(err, &authErr) {
			refuse(w, authErr.Code, authErr.Message)
			return
		}
		logrus.WithFields(logrus.Fields{"error": err.Error()}).Error("MCP request's credential not checked")
		refuse(w, http.StatusInternalServerError, "internal server error")
		return
	}
	h.next.ServeHTTP(w, r)
}

// refuse answers status with the error envelope and the error_type of status.
func refuse(w http.ResponseWriter, status int, message string) {
	apierr.Write(w, status, message, apierr.TypeFor(status))
}

// confirmRequired is the error_type of the refusal of a call of a tool that
// deletes without confirm set to true, as fleetctl's delete commands refuse
// one without --confirm.
const confirmRequired = "confirm-required"

// handle is the tool handler of the action: it checks the call's arguments
// and, for an action that deletes an object, that confirm is true, and for
// one that is sent only at once, that now is true, then
// sends the action's REST request to api with the caller's Authorization
// header, and returns the answer as the tool's result. A call of an action
// that waits for a fleet's members, with wait_seconds and a release other
// than the fleet's, first reads the fleet and its members as the wait will
// (watchFleet), and returns when they have taken the change in, or when the
// seconds run out. A call of an action that changes a metrics setting, with
// wait_seconds, first checks that the caller may read what the wait reads
// (watchMetrics), and returns when every device concerned says where its
// metrics collection stands, or when the seconds run out.
func (a Action) handle(api http.Handler) mcp.ToolHandler {
	return func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args, err := a.checkArguments(req.Params.Arguments)
		if err != nil {
			return toolError(http.StatusBadRequest, err.Error(), apierr.TypeInvalidRequest), nil
		}
		a, err := a.chosen(args)
		var refused *argumentError
		switch {
		case errors.As(err, &refused):
			return toolError(http.StatusBadRequest, err.Error(), apierr.TypeInvalidRequest), nil
		case err != nil:
			// The action itself is at fault, which the caller cannot mend.
			return toolError(http.StatusInternalServerError, err.Error(), apierr.TypeInternal), nil
		}
		if !a.confirmed(args) {
			return toolError(http.StatusBadRequest, a.unconfirmed(args), confirmRequired), nil
		}
		if !a.immediate(args) {
			return toolError(http.StatusBadRequest,
				fmt.Sprintf("%s needs the argument %s set to true; nothing was sent", a.Name, nowName), apierr.TypeInvalidRequest), nil
		}
		var authorization string
		if req.Extra != nil {
			authorization = req.Extra.Header.Get("Authorization")
		}
		seconds, wait, err := a.waitFor(args)
		if err != nil {
			return toolError(http.StatusInternalServerError, err.Error(), apierr.TypeInternal), nil
		}
		switch {
		case wait && a.waitsForMetrics:
			if refusal := watchMetrics(ctx, api, authorization, args); refusal != nil {
				return refusal, nil
			}
		case wait:
			waits, refusal := watchFleet(ctx, api, authorization, args)
			if refusal != nil {
				return refusal, nil
			}
			wait = waits
		}
		status, body, err := a.send(ctx, api, args, authorization)
		if err != nil {
			return toolError(http.StatusInternalServerError, err.Error(), apierr.TypeInternal), nil
		}
		if wait && status < http.StatusBadRequest {
			if a.waitsForMetrics {
				return waitForMetrics(ctx, api, authorization, args, body, seconds), nil
			}
			return waitForFleet(ctx, api, authorization, body, seconds), nil
		}
		return toolResult(status, body), nil
	}
}

// send sends the action's REST request with args, checked by checkArguments,
// to api in process, with authorization as its Authorization header, and
// returns the status and the body of the answer.
func (a Action) send(ctx context.Context, api http.Handler, args map[string]json.RawMessage, authorization string) (int, []byte, error) {
	r, err := a.request(ctx, args, authorization)
	if err != nil {
		return 0, nil, err
	}
	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, r)
	return rec.Code, rec.Body.Bytes(), nil
}

// toolResult turns the REST answer of status and body into a tool result: on
// success the answer's JSON as structured content and as text, {} for an
// answer without a body; on a refusal a tool error whose content is the
// error envelope.
func toolResult(status int, body []byte) *mcp.CallToolResult {
	body = bytes.TrimSpace(body)
	if status >= http.StatusBadRequest {
		if !isErrorEnvelope(body) {
			return toolError(status, http.StatusText(status), apierr.TypeFor(status))
		}
		return &mcp.CallToolResult{
			IsError:           true,
			Content:           []mcp.Content{&mcp.TextContent{Text: string(body)}},
			StructuredContent: json.RawMessage(body),
		}
	}
	if len(body) == 0 {
		body = []byte("{}")
	}
	if !json.Valid(body) {
		return toolError(http.StatusInternalServerError, "the fleet service answered with a body that is not JSON", apierr.TypeInternal)
	}
	return &mcp.CallToolResult{
		Content:           []mcp.Content{&mcp.TextContent{Text: string(body)}},
		StructuredContent: json.RawMessage(body),
	}
}

// toolError is a tool result that is a tool error whose content is the error
// envelope of status, message and errorType.
func toolError(status int, message, errorType string) *mcp.CallToolResult {
	rec := httptest.NewRecorder()
	apierr.Write(rec, status, message, errorType)
	return toolResult(status, rec.Body.Bytes())
}

// isErrorEnvelope reports whether body is the error envelope, {"error":
// {"code": …, …}}.
func isErrorEnvelope(body []byte) bool {
	var envelope struct {
		Error *struct {
			Code int `json:"code"`
		} `json:"error"`
	}
	return json.Unmarshal(body, &envelope) == nil && envelope.Error != nil && envelope.Error.Code != 0
}
