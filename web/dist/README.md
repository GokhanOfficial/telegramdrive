# web/dist

Build output of the web UI (`npm run build`). The Go package in `web/`
embeds this directory into the `telegramdrive` binary.

Only this README is tracked: it lets `go build` succeed before the UI has been
built, in which case the server shows a "web UI not built" page at `/`.
