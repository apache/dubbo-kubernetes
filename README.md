# Apache Kdubbo - Dubbo Mesh 

[![Go Reference](https://pkg.go.dev/badge/github.com/apache/dubbo-kubernetes.svg)](https://pkg.go.dev/github.com/apache/dubbo-kubernetes)
[![Go Report Card](https://goreportcard.com/badge/github.com/apache/dubbo-kubernetes)](https://goreportcard.com/report/github.com/apache/dubbo-kubernetes)
[![License](https://img.shields.io/badge/license-Apache--2.0-green.svg)](https://www.apache.org/licenses/LICENSE-2.0)

Dubbo service mesh enables workloads to join natively, receive policies from the control plane via xDS, and gain capabilities such as load balancing, service discovery, and observability.

## Introduction

> [!WARNING]
> The current version is in the **Alpha** phase.
> 
> Releases `0.4.6–0.4.9` will be in the **Beta** phase.
> 
> Release `0.5.0` will be the first **RC** version.
> 
> Release `0.6.0` will be the first **GA** version.

Dubbo’s control plane provides an abstraction layer over the underlying cluster management platform.

Dubbo component composition:

- **dubbod** — Dubbo xDS control plane. It provides service discovery, configuration and certificate issuance.
- **dubgateway** Dubbo delegation gateway.

## Repositories

Projects are distributed across the code directory repositories:

- [api](https://github.com/dubml/api) — Defines the component level APIs for the Dubbo control plane.

- [xds-api](https://github.com/dubml/xds-api) — Define the xDS API for the Dubbo control plane.

- [client-go](https://github.com/dubml/client-go) — Defines the Kubernetes clients automatically generated for Dubbo control plane resources.

- [triple](https://github.com/dubml/triple) — Defined the triple protocol used by the control plane.

- [dubbod](https://github.com/apache/dubbo-kubernetes/tree/master/dubbod) — The main code directory for the Dubbo control plane.

- [dubboctl](https://github.com/apache/dubbo-kubernetes/tree/master/dubboctl) — Provides dubboctl command line tools for control plane management and other operations.

- [operator](https://github.com/apache/dubbo-kubernetes/tree/master/dubboop) — Provides user friendly options for operating the service mesh.

## License

Apache License 2.0, see [LICENSE](https://github.com/apache/dubbo-kubernetes/blob/master/LICENSE).
