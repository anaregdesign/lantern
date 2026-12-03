# Slice operations

This package provides map, reduce, filter, iteration, and membership
helpers. Each operation defines its callback signature.
The parallel iteration and map paths use `golang.org/x/sync/semaphore`
for concurrency control. Callers supply both the data and callback.
