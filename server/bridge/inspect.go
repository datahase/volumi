package bridge

import (
	"context"
	"net/url"
	"path"
	"strconv"
	"strings"

	"volumi.local/server/drive"
)

// Only NewTestTailnet binds a validated leaf to the journal. A numeric
// endpoint alone never opts an ordinary client into this extension.
func (c *Client) UsesInspection() bool {
	return strings.HasPrefix(c.journalEndpoint, c.endpoint+"#leaf-sha256=")
}

// Inspection is a single authenticated, revision-bound handle resolution.
// Entry nil means the alias no longer resolves. Child nil on a matched
// directory means the requested component was absent at that revision.
type Inspection struct {
	Revision     uint64
	Entry, Child *drive.Entry
	Capacity     drive.Status // only for matched InspectCapacity replies
}

func (c *Client) Inspect(ctx context.Context, p string, id uint64, name string) (Inspection, error) {
	return c.inspect(ctx, p, id, name, false)
}

// InspectCapacity resolves an alias and reads the workspace accounting
// in one request. An unmatched alias never returns usable capacity.
func (c *Client) InspectCapacity(ctx context.Context, p string, id uint64) (Inspection, error) {
	return c.inspect(ctx, p, id, "", true)
}

func (c *Client) inspect(ctx context.Context, p string, id uint64, name string, capacity bool) (Inspection, error) {
	q := url.Values{"path": {p}, "inode": {strconv.FormatUint(id, 10)}}
	if name != "" {
		q.Set("name", name)
	}
	if capacity {
		q.Set("capacity", "1")
	}
	var reply struct {
		Capacity *struct {
			Revision    *uint64
			Used, Quota *int64
		}
		Revision       *uint64
		Matched, Found *bool
		Entry, Child   *drive.Entry
	}
	if err := c.request(ctx, "GET", "inspect?"+q.Encode(), nil, &reply); err != nil {
		return Inspection{}, err
	}
	if reply.Revision == nil || reply.Matched == nil || reply.Found == nil || *reply.Matched != (reply.Entry != nil) || *reply.Found != (reply.Child != nil) {
		return Inspection{}, ErrUpstream
	}
	valid := func(e *drive.Entry) bool {
		return e.Inode >= 2 && e.Size >= 0 && e.Size <= drive.MaxFile && e.Links > 0 && e.Version <= *reply.Revision && e.Mode <= 07777 &&
			(e.Kind == "file" || e.Kind == "dir" || e.Kind == "symlink") && (len(e.CreateVerifier) == 0 || e.Kind == "file" && len(e.CreateVerifier) == 8)
	}
	if e := reply.Entry; e != nil && (!valid(e) || e.Path != p || e.Inode != id) {
		return Inspection{}, ErrUpstream
	}
	if e := reply.Child; e != nil && (reply.Entry == nil || reply.Entry.Kind != "dir" || name == "" || e.Path != path.Join(p, name) || !valid(e)) {
		return Inspection{}, ErrUpstream
	}
	out := Inspection{Revision: *reply.Revision, Entry: reply.Entry, Child: reply.Child}
	if (capacity && *reply.Matched) != (reply.Capacity != nil) {
		return Inspection{}, ErrUpstream
	}
	if st := reply.Capacity; st != nil {
		if st.Revision == nil || *st.Revision != out.Revision || st.Used == nil || st.Quota == nil || *st.Quota <= 0 || *st.Used < 0 || *st.Used > *st.Quota {
			return Inspection{}, ErrUpstream
		}
		out.Capacity = drive.Status{Revision: *st.Revision, Used: *st.Used, Quota: *st.Quota}
	}
	return out, nil
}
