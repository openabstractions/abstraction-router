package router

// Client answers requests through the router in this process, as a caller
// no binding names.
type Client struct{ r *Router }

func (c *Client) Ask(req Request) (Response, error) { return c.r.Answer(req, Unidentified), nil }
