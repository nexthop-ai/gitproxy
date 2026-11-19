# gitproxy

A caching proxy for git clones and fetches of GitHub repositories over HTTPS,
served by a CGI program behind nginx and fcgiwrap.

Clients fetch `https://<proxy>/github.com/<org>/<repo>`; the proxy keeps a bare
mirror of each repository up to date and serves clones from it.

Licensed under the Apache License 2.0; see [LICENSE](LICENSE).
