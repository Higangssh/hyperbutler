# bench/compat: REQ-API-001

The stock docker CLI against a running hyperbutler. It covers the 0.1 scope of
REQ-API-001 (run, exec, logs, pull, build with BuildKit, volumes) and what everyday use
relies on: cp, stdin, the container lifecycle, networks and their DNS, a port published on
Windows, a bind mount of a Windows folder, and image save and load. Compose is
[bench/compose](../compose).

```powershell
powershell -File bench\compat\run.ps1 -Docker "C:\Program Files\hyperbutler\clients\docker.exe" [-Out DIR]
```

The CLI talks to whatever engine the environment selects: `DOCKER_HOST`, or the context in
`DOCKER_CONFIG`. Point it at a test engine. [bench/conformance](../conformance) starts one
on its own pipe. Every container, volume and network the run creates carries the label
`hbcompat=1`, and every image is named `hbcompat/*`. At the start and at the end the run
removes those, and nothing else. The images it pulls (`alpine:3.20` and `nginx:alpine`,
set with `-Image` and `-Web`) stay. A port on `127.0.0.1` is published (`-Port`, default
18190).

`docker build` needs the buildx plugin, or it falls back to the legacy builder and the
BuildKit check fails. That is what users would get too. The CLI finds the plugin through
`cliPluginsExtraDirs` in `DOCKER_CONFIG`'s `config.json` (docs/compat.md, "Buildx and
BuildKit").

It prints PASS or FAIL for each check. It writes `compat.json` to `-Out` and exits with 1
if any check failed.
