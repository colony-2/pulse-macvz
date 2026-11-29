package local

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"

	"github.com/colony-2/pulse-macvz/internal/config"
)

// AuthorizeSource grants read/clone access only; it never imports the builder's
// ownership or rewrites source metadata into the consumer's scope.
func (b *Client) AuthorizeSource(ctx context.Context, name, uid string) error {
	if err := b.mu.LockContext(ctx); err != nil {
		return err
	}
	defer b.mu.Unlock()
	if _, err := b.publishedRecord(name, uid); err != nil {
		return err
	}
	h, err := b.inspect(ctx, name)
	if err != nil {
		return err
	}
	if h.Running || h.State != "stopped" {
		return errors.New("published image is not cold and stopped")
	}
	if b.published == nil {
		b.published = map[string]string{}
	}
	b.published[name] = uid
	return nil
}
func (b *Client) publishedRecord(name, uid string) (*record, error) {
	if !config.Name(name) || uid == "" {
		return nil, errors.New("invalid published image identity")
	}
	data, err := privateFile(filepath.Join(b.path(name), "pulse.json"))
	if err != nil {
		return nil, err
	}
	var file vmFile
	if err = json.Unmarshal(data, &file); err != nil {
		return nil, err
	}
	r := file.Native
	if file.Version != 1 || r == nil || r.UID != uid || r.Spec.Name != name || !r.Reusable {
		return nil, errors.New("published image identity changed or not retained")
	}
	if err := b.binding(r, false); err != nil {
		return nil, err
	}
	return r, nil
}
