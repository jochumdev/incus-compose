module github.com/lxc/incus-compose/benchmarks/ic-dns/ecs_view

go 1.27.5

require (
	github.com/coredns/coredns v1.15.0
	github.com/hashicorp/go-immutable-radix/v2 v2.1.0
	github.com/lxc/incus-compose v0.0.0
	github.com/miekg/dns v1.1.75
)

require (
	github.com/apparentlymart/go-cidr v1.1.1 // indirect
	github.com/beorn7/perks v1.0.1 // indirect
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/coredns/caddy v1.1.4 // indirect
	github.com/flynn/go-shlex v0.0.0-20150515145356-3f9db97f8568 // indirect
	github.com/hashicorp/golang-lru/v2 v2.0.7 // indirect
	github.com/koji-hirono/go-critbit v0.1.1 // indirect
	github.com/munnerz/goautoneg v0.0.0-20191010083416-a7dc8b61c822 // indirect
	github.com/opentracing/opentracing-go v1.2.0 // indirect
	github.com/pandatix/go-abnf v0.6.0 // indirect
	github.com/prometheus/client_golang v1.25.0 // indirect
	github.com/prometheus/client_model v0.6.3 // indirect
	github.com/prometheus/common v0.75.0 // indirect
	github.com/prometheus/procfs v0.23.0 // indirect
	golang.org/x/net v0.65.0 // indirect
	golang.org/x/sys v0.51.0 // indirect
	google.golang.org/protobuf v1.36.12 // indirect
)

replace github.com/lxc/incus-compose => ../../..
