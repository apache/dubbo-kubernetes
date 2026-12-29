# Licensed to the Apache Software Foundation (ASF) under one or more
# contributor license agreements.  See the NOTICE file distributed with
# this work for additional information regarding copyright ownership.
# The ASF licenses this file to You under the Apache License, Version 2.0
# (the "License"); you may not use this file except in compliance with
# the License.  You may obtain a copy of the License at
#
#	http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

BINARIES            := dubboctl dubbod
main_path_dubboctl  := dubboctl/main.go
main_path_dubbod    := dubbod/discovery/cmd/main.go
DUBBOD_BASE_IMAGE   ?=
DOCKER_DIR          = $(BIN_DIR)/docker/dubbod

##@ Build

.PHONY: build
build: $(addprefix build-,$(BINARIES)) ## Build all binaries into bin/ (host OS/arch; override with GOOS=/GOARCH=). Single binary: make build-<name>.

.PHONY: $(addprefix build-,$(BINARIES))
$(addprefix build-,$(BINARIES)): build-%:
	$(GO_BUILD) -o $(BIN_DIR)/$* $(main_path_$*)

.PHONY: docker-base
docker-base: ## Build base images declared in tools/docker.yaml (HUB=/TAG=/PUSH=).
	HUB=$(HUB) TAG=$(TAG) ./tools/build-base-images.sh

.PHONY: docker-dubbod
docker-dubbod: ## Build a local Linux dubbod image (REPO=/TAG=; BUILD_ALL=false builds only dubbod).
	$(MAKE) $(addprefix build-,$(if $(filter true,$(BUILD_ALL)),$(BINARIES),dubbod)) GOOS=linux BIN_DIR=$(DOCKER_DIR)/$(GOARCH)
	docker build --platform linux/$(GOARCH) $(if $(DUBBOD_BASE_IMAGE),--build-arg BASE_IMAGE=$(DUBBOD_BASE_IMAGE)) -f dubbod/discovery/docker/dockerfile.dubbod -t $(IMAGE) $(DOCKER_DIR)

.PHONY: test-dubbosdk
test-dubbosdk: test-dubbosdk-java test-dubbosdk-nodejs test-dubbosdk-python test-dubbosdk-golang test-dubbosdk-rust ## Run unit tests for all dubbosdk SDKs.

.PHONY: test-dubbosdk-java
test-dubbosdk-java: ## Run unit tests for Java dubbosdk.
	mvn -f dubbosdk/java/pom.xml -B test

.PHONY: test-dubbosdk-nodejs
test-dubbosdk-nodejs: ## Run unit tests for Node.js dubbosdk.
	node --test dubbosdk/nodejs/test/*.test.js

.PHONY: test-dubbosdk-python
test-dubbosdk-python: ## Run unit tests for Python dubbosdk.
	PYTHONPATH=dubbosdk/python python3 -m unittest discover -s dubbosdk/python/tests -p 'test_*.py'

.PHONY: test-dubbosdk-golang
test-dubbosdk-golang: ## Run unit tests for Golang dubbosdk.
	go test ./dubbosdk/golang/...

.PHONY: test-dubbosdk-rust
test-dubbosdk-rust: ## Run unit tests for Rust dubbosdk.
	cargo test --manifest-path dubbosdk/rust/Cargo.toml

.PHONY: build-dubbosdk
build-dubbosdk: ## Build unified dubbosdk runtime artifacts into bin/dubbosdk/.
	mkdir -p $(BIN_DIR)/dubbosdk/java $(BIN_DIR)/dubbosdk/nodejs $(BIN_DIR)/dubbosdk/python
	mvn -f dubbosdk/java/pom.xml -B package
	cp dubbosdk/java/target/dubbo-sdk-agent.jar $(BIN_DIR)/dubbosdk/java/dubbo-sdk-agent.jar
	cp -r dubbosdk/nodejs/package.json dubbosdk/nodejs/preload.js dubbosdk/nodejs/lib $(BIN_DIR)/dubbosdk/nodejs/
	cp -r dubbosdk/python/sitecustomize.py dubbosdk/python/dubbo_sdk_agent $(BIN_DIR)/dubbosdk/python/

.PHONY: docker-dubbosdk
docker-dubbosdk: ## Build the unified initContainer image for dubbosdk (REPO=/TAG=).
	docker build --platform linux/$(GOARCH) -f dubbosdk/docker/dockerfile.agent -t $(if $(SDK_AGENT_IMAGE),$(SDK_AGENT_IMAGE),$(REPO)/dubbo-sdk-agent:$(TAG)) .

.PHONY: clone-examples
clone-examples: ## Copy examples/ next to the binaries for release packaging.
	mkdir -p $(BIN_DIR)
	cp -r examples $(BIN_DIR)/examples

.PHONY: clean
clean: ## Remove build artifacts.
	rm -rf $(BIN_DIR)