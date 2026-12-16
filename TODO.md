# TODO

What is not done yet here, and why. When an item is done, remove it from this
file.

## For the maintainer: needs a person, not code

- Verify the hosted CodeQL scan after the history selector changes. The
  2026-12-16 local run of go/sql-injection with CodeQL 2.27.7 went from
  11 findings to zero. The same day's hosted report had no remaining
  findings for the thumbnail decoder, webhook formatter or templates.
