# Database contracts

CI runs every test listed here against a migrated database and fails if one is
missing or skipped.

Each package has its own file so pull requests touching different packages don't
conflict. List `./internal/catalog` tests in `internal/catalog.txt`, and
`./internal/catalog/filesplit` tests in `internal/catalog/filesplit.txt`:

```text
# What breaks for a user if this fails.
./internal/catalog TestExampleDB
```

Keep entries sorted by test name. Two pull requests that both append to the end
of a file conflict.

[`db-contracts.txt`](../db-contracts.txt) holds older entries, and CI still runs
them. When you change one, move it to its package's file.
