package gql

// Resolver is the dependency-injection root for the subgraph. It holds the run
// store the resolvers read through. This file is not regenerated.

import (
	"net/http"

	"github.com/99designs/gqlgen/graphql/handler"
	"github.com/99designs/gqlgen/graphql/handler/extension"
	"github.com/99designs/gqlgen/graphql/handler/transport"
	"github.com/ethan-adams/loupe/internal/run"
	"github.com/ethan-adams/loupe/internal/store"
)

type Resolver struct {
	Store store.Store
}

const (
	maxComplexity = 200 // per query, as scored by gqlgen
	maxRunsLimit  = 100 // most runs one runs(limit:) query returns
)

// NewServer builds the GraphQL HTTP handler for the runs subgraph.
func NewServer(st store.Store) http.Handler {
	cfg := Config{Resolvers: &Resolver{Store: st}}
	// One _entities field loads one run per representation, so it costs that
	// many times its selection. Without this it scores the same for one run
	// or thousands, and a single request could ask for thousands of reads.
	cfg.Complexity.Query.__resolve_entities = func(childComplexity int, representations []map[string]any) int {
		return len(representations) * (childComplexity + 1)
	}
	es := NewExecutableSchema(cfg)
	srv := handler.New(es)
	srv.AddTransport(transport.Options{})
	srv.AddTransport(transport.GET{})
	srv.AddTransport(transport.POST{})
	srv.Use(extension.Introspection{}) // lets tools + the router discover the schema
	// Cap how much work one query can ask for. The control room's queries
	// score well under this.
	srv.Use(extension.FixedComplexityLimit(maxComplexity))
	return srv
}

// toRun maps a stored run to the GraphQL model.
func toRun(r *run.Run) *Run {
	if r == nil {
		return nil
	}
	out := &Run{
		ID:     r.ID,
		Task:   r.Task,
		Status: statusToGQL(r.Status),
		Error:  ptr(r.Error),
		Steps:  make([]*Step, 0, len(r.Steps)),
	}
	for _, s := range r.Steps {
		out.Steps = append(out.Steps, toStep(s))
	}
	return out
}

func toStep(s run.Step) *Step {
	return &Step{
		ID:      s.ID,
		Kind:    kindToGQL(s.Kind),
		Thought: ptr(s.Thought),
		Tool:    ptr(s.Tool),
		Input:   ptr(s.Input),
		Output:  ptr(s.Output),
		IsError: s.IsError,
		Answer:  ptr(s.Answer),
	}
}

func statusToGQL(s run.Status) RunStatus {
	switch s {
	case run.StatusPending:
		return RunStatusPending
	case run.StatusRunning:
		return RunStatusRunning
	case run.StatusSucceeded:
		return RunStatusSucceeded
	case run.StatusFailed:
		return RunStatusFailed
	default:
		return RunStatusPending
	}
}

func kindToGQL(k run.StepKind) StepKind {
	switch k {
	case run.StepThink:
		return StepKindThink
	case run.StepToolCall:
		return StepKindToolCall
	case run.StepObserve:
		return StepKindObserve
	case run.StepFinal:
		return StepKindFinal
	default:
		return StepKindThink
	}
}

// ptr returns nil for an empty string so optional GraphQL fields read as null.
func ptr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
