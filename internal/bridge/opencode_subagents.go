package bridge

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"time"
)

const openCodeSessionLimit = 1024

type openCodeChild struct {
	ID     string `json:"id"`
	Parent string `json:"parentID"`
}

func (s *openCodeServer) close() {
	if s.process == nil {
		return
	}
	if s.subagents && s.session != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		s.stopDelegation(ctx)
		cancel()
	}
	s.process.close()
	s.client.CloseIdleConnections()
	s.process = nil
}

func (s *openCodeServer) checkDelegation(ctx context.Context) error {
	tree, err := s.sessionTree(ctx)
	if err != nil {
		return err
	}
	if len(tree) != 1 {
		return errors.New("new OpenCode session already has children")
	}
	return s.interrupt(ctx, s.session)
}

// Verify each parent link against the authenticated session registry. CLI
// output remains restricted to the root session, including during delegation.
func (s *openCodeServer) sessionTree(ctx context.Context) ([]string, error) {
	if !openCodeSessionID.MatchString(s.session) {
		return nil, errors.New("invalid OpenCode root session")
	}
	seen := map[string]bool{s.session: true}
	tree := []string{s.session}
	for i := 0; i < len(tree); i++ {
		parent := tree[i]
		children, err := s.sessionChildren(ctx, parent)
		if err != nil {
			return nil, err
		}
		for _, child := range children {
			if seen[child.ID] || child.Parent != parent || !openCodeSessionID.MatchString(child.ID) {
				return nil, errors.New("OpenCode returned an unrelated or invalid child session")
			}
			if len(tree) >= openCodeSessionLimit {
				return nil, errors.New("OpenCode session tree exceeds the supported size")
			}
			seen[child.ID] = true
			tree = append(tree, child.ID)
		}
	}
	return tree, nil
}

func (s *openCodeServer) sessionChildren(ctx context.Context, parent string) ([]openCodeChild, error) {
	var children []openCodeChild
	if s.major == 1 {
		target := s.endpoint + "/session/" + parent + "/children"
		err := openCodeSessionRequest(ctx, s.client, http.MethodGet, target, s.password, s.dir, nil, 200, &children)
		if err == nil && children == nil {
			err = errors.New("OpenCode did not provide a child session list")
		}
		return children, err
	}
	query := url.Values{"parentID": {parent}, "limit": {"100"}}
	for {
		var response struct {
			Data   []openCodeChild `json:"data"`
			Cursor struct {
				Next string `json:"next"`
			} `json:"cursor"`
		}
		target := s.endpoint + "/api/session?" + query.Encode()
		if err := openCodeSessionRequest(ctx, s.client, http.MethodGet, target, s.password, s.dir, nil, 200, &response); err != nil {
			return nil, err
		}
		if response.Data == nil || len(children)+len(response.Data) >= openCodeSessionLimit {
			return nil, errors.New("OpenCode did not provide a complete child session list")
		}
		children = append(children, response.Data...)
		if response.Cursor.Next == "" {
			return children, nil
		}
		if len(response.Data) == 0 || response.Cursor.Next == query.Get("cursor") {
			return nil, errors.New("OpenCode returned an invalid child session cursor")
		}
		query.Set("cursor", response.Cursor.Next)
	}
}

func (s *openCodeServer) interrupt(ctx context.Context, id string) error {
	var v1 *bool
	var v2 struct {
		Interrupted *bool `json:"interrupted"`
	}
	target := s.endpoint + "/session/" + id + "/abort"
	var response any = &v1
	if s.major == 2 {
		target = s.endpoint + "/api/session/" + id + "/interrupt"
		response = &v2
	}
	err := openCodeSessionRequest(ctx, s.client, http.MethodPost, target, s.password, s.dir, nil, 200, response)
	if err == nil && v1 == nil && v2.Interrupted == nil {
		return errors.New("OpenCode did not acknowledge the session interrupt")
	}
	return err
}

func (s *openCodeServer) stopDelegation(ctx context.Context) {
	_ = s.interrupt(ctx, s.session)
	tree, err := s.sessionTree(ctx)
	if err != nil {
		return
	}
	// Interrupt descendants before a final parent interrupt. Completion
	// reports can wake the parent while child cancellation is settling.
	for i := len(tree) - 1; i > 0; i-- {
		_ = s.interrupt(ctx, tree[i])
	}
	_ = s.interrupt(ctx, s.session)
}
