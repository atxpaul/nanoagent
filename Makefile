# NanoAgent: build, test and deploy to the server.
#
# The server address is not kept in the repository. Put it in deploy.local.mk
# (ignored by git):
#     DEPLOY_HOST = root@10.0.0.10
# or pass it each time: make deploy DEPLOY_HOST=root@10.0.0.10
#
# Recipes only use go, tar, ssh and scp, so they work from PowerShell, cmd and
# bash. ssh asks for the password until you run make ssh-key once.

-include deploy.local.mk

# A 32-bit make on Windows does not see System32\OpenSSH; Sysnative points there.
OPENSSH := $(if $(wildcard C:/Windows/Sysnative/OpenSSH/ssh.exe),C:/Windows/Sysnative/OpenSSH/,)
EXE     := $(if $(OPENSSH),.exe,)
SSH     ?= $(OPENSSH)ssh$(EXE)
SCP     ?= $(OPENSSH)scp$(EXE)
KEYGEN  ?= $(OPENSSH)ssh-keygen$(EXE)
# Your SSH key, created by make ssh-key if missing.
KEY     ?= $(subst \,/,$(or $(USERPROFILE),$(HOME)))/.ssh/id_ed25519

DIST    := dist
BIN     := $(DIST)/nanoagent
PKG     := $(DIST)/nanoagent.tgz
VERSION ?= dev
REPO    ?= atxpaul/nanoagent
CONFIG  := /etc/nanoagent/config.yaml
# Runs a nanoagent command on the server as the service user, with its secrets.
AS_AGENT := set -a; . /etc/nanoagent/env; set +a; setpriv --reuid=nanoagent --regid=nanoagent --clear-groups

.DEFAULT_GOAL := help
.PHONY: help test build package deploy deploy-notest deploy-release restart status logs rollback check host ssh-key ssh-key-install

help:
	@echo make test           go vet and go test
	@echo make build          build the Linux binary in $(DIST)/
	@echo make deploy         test, build, upload and restart - rolls back if it fails to start
	@echo make deploy-notest  the same without running the tests
	@echo make deploy-release TAG=v1.2.3  install a GitHub release, as /update does
	@echo make restart        restart the service
	@echo make status         service state and last log lines
	@echo make logs           follow the log - Ctrl+C to stop
	@echo make check          test Proxmox and SSH from the server, as /check does
	@echo make rollback       go back to the previous version, as /rollback does
	@echo make ssh-key        install your SSH key on the server, so no more passwords

test:
	go vet ./...
	go test ./...

# A static Linux binary, whatever the machine building it.
build: export CGO_ENABLED = 0
build: export GOOS = linux
build: export GOARCH = amd64
build:
	go build -trimpath -ldflags="-s -w -X main.version=$(VERSION)" -o $(BIN) ./cmd/nanoagent

package: build
	tar czf $(PKG) -C $(DIST) nanoagent -C ../deploy update.sh prestart.sh -C systemd nanoagent.service

host:
	$(if $(DEPLOY_HOST),,$(error DEPLOY_HOST is not set: create deploy.local.mk with DEPLOY_HOST = root@<server>))

# Copies the package, unpacks it into a fixed directory and runs
# deploy/update.sh. Nothing is piped into ssh: it must be free to ask for the
# password. Remote commands carry no $: each local shell would expand it.
UP := /tmp/nanoagent-up

deploy: test deploy-notest

deploy-notest: host package
	$(SCP) $(PKG) $(DEPLOY_HOST):$(UP).tgz
	$(SSH) $(DEPLOY_HOST) "rm -rf $(UP) && mkdir -m 700 $(UP) && tar xzf $(UP).tgz --no-same-owner -C $(UP) && rm -f $(UP).tgz && sh $(UP)/update.sh $(UP)"

# Installs a published release instead of a local build: needs the gh CLI.
deploy-release: host
	$(if $(TAG),,$(error TAG is not set: make deploy-release TAG=v1.2.3))
	gh release download $(TAG) --repo $(REPO) --pattern nanoagent-linux-amd64 --pattern SHA256SUMS --dir $(DIST)/$(TAG) --clobber
	tar czf $(PKG) -C $(DIST)/$(TAG) nanoagent-linux-amd64 SHA256SUMS -C ../../deploy update.sh prestart.sh -C systemd nanoagent.service
	$(SCP) $(PKG) $(DEPLOY_HOST):$(UP).tgz
	$(SSH) $(DEPLOY_HOST) "rm -rf $(UP) && mkdir -m 700 $(UP) && tar xzf $(UP).tgz --no-same-owner -C $(UP) && rm -f $(UP).tgz && cd $(UP) && sha256sum --ignore-missing -c SHA256SUMS && mv nanoagent-linux-amd64 nanoagent && sh $(UP)/update.sh $(UP)"

restart: host
	$(SSH) $(DEPLOY_HOST) "systemctl restart nanoagent && sleep 3 && systemctl is-active nanoagent"

status: host
	$(SSH) $(DEPLOY_HOST) "systemctl status nanoagent --no-pager -n 0; journalctl -u nanoagent -n 15 --no-pager -o cat"

logs: host
	$(SSH) -t $(DEPLOY_HOST) "journalctl -u nanoagent -f -n 50 -o cat"

check: host
	$(SSH) $(DEPLOY_HOST) "$(AS_AGENT) /usr/local/bin/nanoagent check --config $(CONFIG)"

rollback: host
	$(SSH) $(DEPLOY_HOST) "$(AS_AGENT) /usr/local/bin/nanoagent rollback --config $(CONFIG) && systemctl restart nanoagent && sleep 3 && systemctl is-active nanoagent"

# Creates your key if needed (it asks for an optional passphrase) and adds its
# public half to root's authorized_keys on the server. Asks the password once.
ssh-key: host
	$(if $(wildcard $(KEY)),,$(KEYGEN) -t ed25519 -f $(KEY))
	$(MAKE) --no-print-directory ssh-key-install

ssh-key-install: host
	$(if $(wildcard $(KEY).pub),,$(error $(KEY).pub not found))
	$(SSH) $(DEPLOY_HOST) "mkdir -p .ssh && chmod 700 .ssh && touch .ssh/authorized_keys && chmod 600 .ssh/authorized_keys && (grep -qF '$(word 2,$(file < $(KEY).pub))' .ssh/authorized_keys || echo '$(strip $(file < $(KEY).pub))' >> .ssh/authorized_keys) && echo key installed"
