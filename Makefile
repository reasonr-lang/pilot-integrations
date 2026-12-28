GO ?= go
# The framework tools (reasonr, reasonr-build: make tools) and the model this
# service is built against: pilot-model at the tag MODEL, checked out by
# make deps into .deps/pilot-model with its modules in the module cache, and
# the model's reasonrd (its reasonrd.yaml: the engine with the pilot's
# native modules, which the standard reasonrd does not link).
# PILOT_MODEL=<a checkout of pilot-model> takes another one.
# reasonr from reasonr-compiler at COMPILER, reasonr-build from reasonr-engine at REASONR.
COMPILER ?= v0.8.2
REASONR ?= v0.8.2
MODEL ?= v0.8.2
PILOT_MODEL ?= .deps/pilot-model
export PILOT_MODEL := $(abspath $(PILOT_MODEL))

# The OpenStreetMap extract of the metro area (BBBike) and the OSRM image
# that prepares its routing graph (make map, compose.yaml).
MAP_URL ?= https://download.bbbike.org/osm/bbbike/Austin/Austin.osm.pbf
OSRM ?= ghcr.io/project-osrm/osrm-backend:v5.27.1

# The address index of Texas for Photon (make photon): GraphHopper's dump of
# the US Photon index, Texas's places kept of it as it streams in.
PHOTON_DUMP ?= https://download1.graphhopper.com/public/north-america/usa/photon-dump-usa-1.0-latest.jsonl.zst
PHOTON ?= 1.3.0
PHOTON_JAR := data/photon/photon-$(PHOTON).jar

# The PBX: FreeSWITCH with freeswitch/ as its configuration (make pbx). Its
# event socket is localhost:8021, browsers' softphones register over SIP on
# ws://localhost:5066. EXT_IP is the address the softphones reach its
# media at.
FREESWITCH ?= safarov/freeswitch:latest
SIP_PASSWORD ?= fareline
ESL_PASSWORD ?= ClueCon
EXT_IP ?= 127.0.0.1
# A pilot-ui web build for the browser agent's test (TestBrowserAgent).
PILOT_UI ?=

.PHONY: image
# The integrations' image alone; images: the map's two too, from data/
# (the nightly run, or a change of the map's data).
image:
	docker build -f src/Dockerfile -t fareline-integrations:0.8.2 .

.PHONY: all check deps tools fmt-check vet lint test test-race build images map photon pbx pbx-stop test-pbx

all: check

check: fmt-check vet lint test

deps:
	if [ "$(PILOT_MODEL)" = "$(CURDIR)/.deps/pilot-model" ]; then \
	  rm -rf .deps/pilot-model && git clone -q --depth 1 --branch $(MODEL) https://github.com/reasonr-lang/pilot-model .deps/pilot-model; \
	fi
	cd "$(PILOT_MODEL)" && reasonr mod download
	cd "$(PILOT_MODEL)" && reasonr-build -f reasonrd.yaml -o "$${GOBIN:-$$($(GO) env GOPATH)/bin}/reasonrd"

tools:
	$(GO) install github.com/reasonr-lang/reasonr-compiler/cmd/reasonr@$(COMPILER)
	$(GO) install github.com/reasonr-lang/reasonr-engine/cmd/reasonr-build@$(REASONR)

fmt-check:
	@out=$$(gofmt -l src); if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi

vet:
	cd src/integrations && $(GO) vet ./...

lint:
	cd src/integrations && staticcheck ./...

# The tests read the model outside this module: -count=1.
test:
	cd src/integrations && $(GO) test -count=1 ./...

test-race:
	cd src/integrations && $(GO) test -race -count=1 ./...

# The service's binary in bin/ (never in src/).
build:
	cd src/integrations && CGO_ENABLED=0 $(GO) build -o ../../bin/fareline-integrations .

# The fareline-integrations image: src/Dockerfile, the context is this
# directory; fareline-osrm, OSRM with the graph of make map baked in; and
# fareline-photon, Photon with the index of make photon baked in.
images: image
	test -f data/austin.osrm.mldgr || $(MAKE) map
	docker build -f src/osrm.Dockerfile -t fareline-osrm:0.7.10 data
	test -d data/photon/photon_data || $(MAKE) photon
	docker build -f src/photon.Dockerfile -t fareline-photon:0.7.10 data/photon

# The routing graph of the metro area in data/ for compose.yaml. The
# extract is downloaded once (CI keeps it in its cache): bbbike.org does not
# always answer (2026-12-26, 2026-12-28).
map:
	mkdir -p data
	test -s data/austin.osm.pbf || { curl -fL --retry 10 --retry-all-errors --retry-delay 60 --connect-timeout 30 \
	  -o data/austin.osm.pbf.part $(MAP_URL) && mv data/austin.osm.pbf.part data/austin.osm.pbf; }
	docker run --rm -v "$(CURDIR)/data:/data" $(OSRM) osrm-extract -p /opt/car.lua /data/austin.osm.pbf
	docker run --rm -v "$(CURDIR)/data:/data" $(OSRM) osrm-partition /data/austin.osrm
	docker run --rm -v "$(CURDIR)/data:/data" $(OSRM) osrm-customize /data/austin.osrm

# The address index of Texas in data/photon/photon_data: the US dump streams
# through cmd/photonregion, which keeps the places of Texas (data/photon/
# texas.jsonl, the country never on the disk), and Photon imports them.
photon:
	mkdir -p data/photon
	test -f $(PHOTON_JAR) || curl -fL -o $(PHOTON_JAR) https://github.com/komoot/photon/releases/download/$(PHOTON)/photon-$(PHOTON).jar
	test -s data/photon/texas.jsonl || docker run --rm -v "$(CURDIR):/w" -w /w/src/integrations golang:1.27-bookworm bash -c \
	  'apt-get update -qq && apt-get install -y -qq zstd >/dev/null && set -o pipefail; \
	  curl -fsSL $(PHOTON_DUMP) | zstd -dc | go run ./cmd/photonregion -state TX > /w/data/photon/texas.jsonl.part && mv /w/data/photon/texas.jsonl.part /w/data/photon/texas.jsonl'
	rm -rf data/photon/photon_data
	docker run --rm -v "$(CURDIR)/data/photon:/photon" eclipse-temurin:21-jre \
	  java -Xmx3g -jar /photon/photon-$(PHOTON).jar import -import-file /photon/texas.jsonl -languages en,es -data-dir /photon

pbx:
	docker rm -f fareline-pbx >/dev/null 2>&1 || true
	docker run -d --name fareline-pbx --platform linux/amd64 \
	  -v "$(CURDIR)/freeswitch:/etc/freeswitch" \
	  -e FARELINE_SIP_PASSWORD=$(SIP_PASSWORD) -e FARELINE_ESL_PASSWORD=$(ESL_PASSWORD) -e FARELINE_EXT_IP=$(EXT_IP) \
	  -p 8021:8021 -p 5060:5060/udp -p 5066:5066 -p 16384-16484:16384-16484/udp $(FREESWITCH)
	until docker exec fareline-pbx fs_cli -p $(ESL_PASSWORD) -x status >/dev/null 2>&1; do sleep 1; done

pbx-stop:
	docker rm -f fareline-pbx

# The call center's test against the PBX (make pbx first).
test-pbx:
	cd src/integrations && FREESWITCH=localhost:8021 FARELINE_ESL_PASSWORD=$(ESL_PASSWORD) \
	  PILOT_UI=$(PILOT_UI) $(GO) test -count=1 -run 'TestTelephony|TestBrowserAgent' -v ./...

# The stages of continuous delivery (reasonr-release): commit — the fast
# checks, no service, run before every commit by .githooks/pre-commit
# (git config core.hooksPath .githooks) and first in a release, every
# repository at once; acceptance — the slower checks, against the
# services (REASONR_TEST_*), after it.
.PHONY: commit acceptance
commit: check
acceptance:
