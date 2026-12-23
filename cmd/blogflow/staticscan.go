package main

import "github.com/khaines/blogflow/internal/gitops"

// withStaticScan runs after when the wrapped reloader succeeded: the static check
// reports the content that was just published and must never delay the reload or
// turn its own failure into one.
func withStaticScan(next gitops.ContentReloader, after func()) gitops.ContentReloader {
	if after == nil {
		return next
	}
	return func() error {
		if err := next(); err != nil {
			return err
		}
		after()
		return nil
	}
}
