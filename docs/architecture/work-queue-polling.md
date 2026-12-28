# Work queue polling

Background workers take their work from PostgreSQL tables: admin jobs, scan
runs, history imports, notification attempts, change outboxes, playback rows to
clean up. When each worker polls its own empty table, an idle server runs
hundreds of statements a minute. Loops that start together also fire together,
which holds a pool connection open for each of them, and every idle PostgreSQL
backend keeps its catalog cache and prepared statements in memory.

`internal/database/workpoll` asks for all of them at once. Once a second it runs
one `SELECT` with an `EXISTS` per queue that is due, and wakes the workers whose
queue holds work. A worker registers its queue where it starts:

```go
queued := queues.Watch(workpoll.Queue{
	Name:    "admin_jobs",
	HasWork: `EXISTS (SELECT 1 FROM admin_jobs WHERE status IN ('queued', 'running'))`,
	Every:   5 * time.Second,
})
```

It then waits on `queued.C` and, as a fallback, `queued.Interval`: five minutes,
and five seconds more for each queue registered before it.

- **The answer is state, not an event.** Work another server, a trigger or an
  earlier process wrote is found on the next check. Nothing is lost with a
  dropped message, a Redis restart or a node, and Redis is not needed.
- **`HasWork` covers recovery.** It stays true while a row could need this
  server, such as a job another server is running and might not finish. The
  worker then keeps the pace it had with its own poll.
- **A queue that cannot be checked wakes its worker at its own pace**, as a poll
  of its own would. When the shared statement fails or takes over two seconds,
  the poller checks each queue on its own, half a second at most, on a connection
  that has just answered. One whose table is locked, whose condition the server
  rejects or that loses the connection stays out of the shared statement for a
  minute, so it does not hold up or wake the others. The log names it once.
  Waiting for a connection, or getting a dead one from the pool, does not count
  against a queue. In an outage every worker that is due is woken.
- **`Every` is the worker's pace.** It is how often the queue is checked and how
  often the worker is woken while work remains.
- **State held in memory needs its own timer.** A worker that also watches
  something only this process knows, such as a prepared stream it holds, keeps
  its interval from the moment it holds one. The row can come and go between two
  checks.

Use an index for `HasWork` on a table that grows. The tests in
`cmd/silo/work_queues_db_test.go` start every worker. They check that it takes its
signals, and that its condition is false on empty tables and true for a row the
worker would claim. They fail for a worker they do not start, so add a new one
there.

Loops that follow a clock or a setting rather than a queue keep their own
timers: heartbeats and leases, settings and key reloads, plugin and task
schedules, the library monitor, seek preview jobs, plugin event deliveries and
the sweep that restores stop markers in Redis. Give a new one a ticker from
`internal/pace`, so it does not fire together with the others.
