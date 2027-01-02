package rootd

import (
	"fmt"
	"path/filepath"

	"smith/internal/tally"
)

// RequestCount is how often one agent asked its owner for leave, against
// the work that it did.
type RequestCount struct {
	Agent string `json:"agent"`
	tally.Tally
}

// countRequests answers the op "requests", for one agent or for all that
// are in Matrix, from the record that each agent's bridge keeps. The record
// says what was asked, and is the bridge account's alone: only the numbers
// leave this service.
func (s *Server) countRequests(agent string) Response {
	names := []string{agent}
	if agent == "" {
		names = s.agentNames()
	}
	resp := Response{OK: true}
	for _, n := range names {
		a, err := s.readAgent(n)
		switch {
		case err != nil && agent == "":
			continue
		case err != nil:
			return Response{Error: err.Error()}
		case !a.inMatrix() && agent == "":
			continue
		case !a.inMatrix():
			return Response{Error: noMatrix(a, "it asks you nothing that could be counted here")}
		}
		record, err := readLimited(filepath.Join(s.agentDir(a.Name), "bridge", "requests.jsonl"), maxBridgeRecord)
		if err != nil {
			return Response{Error: fmt.Sprintf("reading what %s has asked: %v", a.Name, err)}
		}
		resp.Requests = append(resp.Requests, RequestCount{a.Name, tally.Count(record)})
	}
	return resp
}
