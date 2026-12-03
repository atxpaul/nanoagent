# Releases, updates and rollback

## Publishing a version

Every push and pull request runs `ci.yml`: vet, tests with `-race`, gofmt and
the Linux binaries (amd64 and arm64), through the reusable `build.yml`.

A tag publishes a GitHub Release with those binaries and `SHA256SUMS`:

```sh
git tag v0.2.0
git push origin v0.2.0
```

The version is embedded in the binary (`nanoagent version`, `/version`).

## Updating from Telegram

| Command | What it does |
|---|---|
| `/version` | running version, the previous one and the installed ones |
| `/update` | shows the latest release and its notes, with Run and Cancel buttons |
| `/update v0.2.0` | the same for a specific release, older ones included |
| `/rollback` | goes back to the previous version, after confirming |

On Run, the bot downloads the binary for its platform, checks it against
`SHA256SUMS`, runs it against the current config (`tools list`), switches to
it and restarts. When the new version has stayed up for a short while it
confirms the update in the chat.

Settings, entered with `/set`:

- `github.repo`: `owner/name` of the repository with the releases.
- `github.token`: only for a private repository; a fine-grained token with
  read-only *Contents* access to that repository.

## Automatic rollback

A new version starts as *pending*. `deploy/prestart.sh` runs before every
start (`ExecStartPre`) and counts the starts of a pending version. If it fails
to come up three times, current goes back to the previous version, and the
bot reports it in the chat once it is running again. The script does not
depend on the binary it guards.

## Layout on the server

```
/var/lib/nanoagent/releases/<version>/nanoagent   installed versions (three kept)
/var/lib/nanoagent/current -> releases/<version>  what systemd starts
/var/lib/nanoagent/update.state                    previous, pending, attempts
/usr/local/lib/nanoagent/prestart.sh               automatic rollback
/usr/local/bin/nanoagent -> /var/lib/nanoagent/current/nanoagent
```

Everything lives in the service's state directory, so updates need no root.

## Deploying from a development machine

`make deploy` installs a local build the same way, as version
`manual-<date>`; `make deploy-release TAG=v1.2.3` installs a published release
(checked against its `SHA256SUMS` on the server), named by its version; and
`make rollback` runs the same rollback as `/rollback`.
The server address goes in `deploy.local.mk` (ignored by git):

```make
DEPLOY_HOST = root@10.0.0.10
```

`make help` lists the other targets.
