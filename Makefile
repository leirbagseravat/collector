SHELL := /bin/bash
COMPOSE := docker compose

.PHONY: demo up build down clean logs ps traffic test-shutdown wait-healthy

## demo: build, start everything, wait for health, then generate sample traffic
demo: up wait-healthy traffic
	@echo ""
	@echo "=================================================================="
	@echo " Demo is up. Open Grafana:  http://localhost:3000"
	@echo "   Dashboards -> 'Logs Overview'"
	@echo " Elasticsearch:             http://localhost:9200"
	@echo "=================================================================="

## up: build images and start the stack in the background
up:
	$(COMPOSE) up -d --build

## build: build the service images
build:
	$(COMPOSE) build

## down: stop and remove containers (keeps volumes)
down:
	$(COMPOSE) down

## clean: stop and remove containers AND volumes (fresh slate)
clean:
	$(COMPOSE) down -v

## logs: tail logs from all services
logs:
	$(COMPOSE) logs -f

## ps: show container status
ps:
	$(COMPOSE) ps

## wait-healthy: block until postgres + elasticsearch report healthy
wait-healthy:
	@echo "Waiting for Postgres and Elasticsearch to become healthy..."
	@for i in $$(seq 1 60); do \
		pg=$$($(COMPOSE) ps postgres --format '{{.Health}}' 2>/dev/null); \
		es=$$($(COMPOSE) ps elasticsearch --format '{{.Health}}' 2>/dev/null); \
		if [ "$$pg" = "healthy" ] && [ "$$es" = "healthy" ]; then echo "  ...healthy"; exit 0; fi; \
		sleep 2; \
	done; \
	echo "Timed out waiting for health" >&2; $(COMPOSE) ps; exit 1

## traffic: generate sample requests (normal, errors, slow query)
traffic:
	./scripts/generate-traffic.sh

## test-shutdown: prove logs are flushed on SIGTERM (no data loss)
test-shutdown:
	./scripts/test-shutdown-flush.sh
