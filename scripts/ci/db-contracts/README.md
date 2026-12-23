# Database contracts

CI runs every test listed here against a migrated database, and fails if one is
missing or skipped.

Each package has its own file, so pull requests to different packages don't
conflict. List a test of `./internal/catalog` in `internal/catalog.txt`, and one
of `./internal/catalog/filesplit` in `internal/catalog/filesplit.txt`:

```text
# What breaks for a user if this fails.
./internal/catalog TestExampleDB
```

Keep the entries in a file in order of test name. Two pull requests that both
add to the end of a file conflict.

[`db-contracts.txt`](../db-contracts.txt) holds the tests listed before the
split, and CI still runs them. When you change one of its entries, move it to
its package's file.
