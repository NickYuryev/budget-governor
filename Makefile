.PHONY: install up up-all down reset build logs reset-password migrate seed smoke demo demo-up bench test test-gateway test-controlplane test-advisor test-reconciliation clean

# Load the repo-root .env (API keys, OPENROUTER_SIMULATE) when there is one.
COMPOSE := docker compose $(if $(wildcard .env),--env-file .env,) -f deploy/docker-compose.yml
# Every service, so down/reset also stop the monitoring ones.
ALL := --profile monitoring
# Scripts that create tenants need the token make install generated.
TOKEN := $(if $(wildcard .env),PLATFORM_BOOTSTRAP_TOKEN="$$(sed -n 's/^PLATFORM_BOOTSTRAP_TOKEN=//p' .env)",)

# First run: .env with random secrets, OpenRouter key, start, wait, print URLs.
install:
	bash scripts/install.sh $(ARGS)

# Core services; MONITORING=1 (or make up-all) adds Prometheus, Grafana & co.
up:
	$(COMPOSE) $(if $(MONITORING),$(ALL),) up -d --build
	@echo "Console:       http://localhost:4000"
	@echo "Gateway:       http://localhost:8080 (teammates: http://<this machine's LAN IP>:8080)"
	@echo "Control plane: http://localhost:8081 (this machine only)"
	@$(if $(MONITORING),echo "Prometheus:    http://localhost:9091"; echo "Grafana:       http://localhost:3000 (admin / GF_ADMIN_PASSWORD in .env)",echo "Monitoring:    make up-all")

up-all:
	$(MAKE) up MONITORING=1

down:
	$(COMPOSE) $(ALL) down

# Deletes the local Postgres/Redis/Grafana volumes and the saved seed keys.
reset:
	$(COMPOSE) $(ALL) down -v
	rm -f scripts/.seed_output.json scripts/.seed_output.env

build:
	$(COMPOSE) build

logs:
	$(COMPOSE) logs -f

# Console manager password; keeps the team and its keys.
reset-password:
	$(COMPOSE) exec dashboard python -m app.console
	$(COMPOSE) restart dashboard

migrate:
	$(COMPOSE) run --rm migrate

seed:
	$(TOKEN) python3 scripts/seed.py

smoke:
	$(TOKEN) bash scripts/smoke.sh

demo:
	$(TOKEN) bash scripts/demo.sh $(ARGS)

demo-up:
	$(TOKEN) bash scripts/demo.sh --up

bench:
	$(TOKEN) bash scripts/benchmark.sh

# Runs every service's own test suite. Each has its own Python venv
# (controlplane/.venv, advisor/.venv, reconciliation/.venv) -- create
# them first with `python3 -m venv <dir> && pip install -e ".[dev]"` if
# this is a fresh checkout; the Go module downloads its own deps via
# `go test` directly.
test: test-gateway test-controlplane test-advisor test-reconciliation

test-gateway:
	cd gateway && go build ./... && go test ./...

test-controlplane:
	cd controlplane && . .venv/bin/activate && PYTHONPATH=. pytest -q

test-advisor:
	cd advisor && . .venv/bin/activate && pytest -q

test-reconciliation:
	cd reconciliation && . .venv/bin/activate && pytest -q

clean: down
	rm -rf loadtest/results/*.json
