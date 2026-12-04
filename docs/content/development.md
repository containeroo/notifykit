# Development

## Library checks

```sh
make test
```

This runs formatting, `go vet`, and race-enabled tests with coverage. CI checks
Go 1.27 and the current stable Go release. For an HTML coverage report:

```sh
make cover
```

## Examples

Run the examples from the repository root:

```sh
go run ./examples/single
go run ./examples/multiple
```

They use local HTTP test servers. Example webhook JSON and email HTML templates
are also available in the repository's
[examples directory](https://github.com/containeroo/notifykit/tree/main/examples).
The email template expects application-specific check-in data; adapt it to your
own notification type.

## Documentation

Edit the Markdown pages in `docs/content` and the Kumbuka site settings in
`docs/site.yaml`. Use relative Markdown links such as `[Retries](retries.md)`.

From the repository root, build the site with the pinned Kumbuka CLI:

```sh
make site
```

Upload the generated `docs/site` directory to your static host. For a deployment
under a path prefix, set `site_url` in the YAML file to the deployment URL.

To open a local preview that rebuilds when you edit a page, run:

```sh
make site-serve
```
