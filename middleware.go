package billing

import (
	"go.laravel.com/auth"
	"go.laravel.com/web"
)

// RequireSubscription is middleware that lets through only logged-in users
// of type U with a valid subscription of Type, and, when Plans are given, on
// one of them. Guests get a 401. Other users are redirected to RedirectTo
// when it is set and the request doesn't expect JSON, and get
// [ErrSubscriptionRequired] (402 Payment Required) otherwise:
//
//	route.Middleware(billing.RequireSubscription[models.User]{RedirectTo: "/pricing"}).Group(func(route *routing.Router) {
//		route.Get("/dashboard", dashboard.Show)
//	})
//
// Add it after the application's auth.Session middleware.
type RequireSubscription[U any] struct {
	// Type is the subscription's type. It is DefaultType unless set.
	Type string
	// Plans limits the subscriptions that pass to these Stripe price IDs
	// or Razorpay plan IDs.
	Plans []string
	// RedirectTo is where users without a subscription go, such as your
	// pricing page.
	RedirectTo string
}

// Handle runs the middleware.
func (m RequireSubscription[U]) Handle(r *web.Request, next web.Next) *web.Response {
	if auth.ID(r) == "" {
		return web.Fail(auth.ErrUnauthenticated)
	}
	subscribed, err := Subscribed(r, auth.User[U](r), m.Type, m.Plans...)
	if err != nil {
		return web.Fail(err)
	}
	if subscribed {
		return next(r)
	}
	if m.RedirectTo != "" && !r.ExpectsJSON() {
		return web.Redirect(m.RedirectTo)
	}

	return web.Fail(ErrSubscriptionRequired)
}
