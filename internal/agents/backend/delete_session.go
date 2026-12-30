package backend

import (
	"context"
	"errors"
	"net/url"
	"strings"
)

func (c *Codex) DeleteSession(ctx context.Context, id string) error {
	if err := c.dropThread(id); err != nil {
		return err
	}
	rpc, release, err := c.sessionClient(ctx)
	if err != nil {
		return err
	}
	defer release()
	err = rpc.call(ctx, "thread/delete", map[string]any{"threadId": id}, nil)
	var native *rpcError
	if errors.As(err, &native) && native.Code == -32600 && strings.HasPrefix(native.Message, "no rollout found for thread id ") {
		return nil
	}
	return err
}
func (o *OpenCode) DeleteSession(ctx context.Context, id string) error {
	if err := o.ensureManaged(ctx); err != nil {
		return err
	}
	err := o.call(ctx, "DELETE", "/api/session/"+url.PathEscape(id), nil, nil)
	var status *ocHTTPError
	if errors.As(err, &status) && status.status == 404 {
		return nil
	}
	return err
}

func (o *OpenCode) DeleteAppToolSession(id string) error {
	o.toolMu.Lock()
	child := o.toolInstances[id]
	delete(o.toolInstances, id)
	o.toolMu.Unlock()
	if child != nil {
		return child.Close()
	}
	return nil
}
