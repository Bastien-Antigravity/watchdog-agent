package supervisor

// =============================================================================
// ESSENTIAL PROCESS:
// Binary build executor and topological shutdown tier sorter for supervised
// ecosystem microservices.
//
// DATA FLOW:
// 1. BuildService invokes configured build commands inside each service directory.
// 2. ShutdownTiers groups services in reverse dependency order for clean teardown.
//
// KEY PARAMETERS:
// - svc.BuildCmd / svc.BuildArgs: Build command specification for compiled services.
// =============================================================================

import (
	"fmt"
	"os"
	"os/exec"
)

// -----------------------------------------------------------------------------

// BuildService executes the compilation step for a service.
func BuildService(svc *Service) error {
	if svc.BuildCmd == "" {
		return nil
	}

	LogInfo(svc.Name, "Compiling binary with %s %v...", svc.BuildCmd, svc.BuildArgs)
	cmd := exec.Command(svc.BuildCmd, svc.BuildArgs...)
	cmd.Dir = svc.Path
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("build failed for %s: %w", svc.Name, err)
	}
	LogInfo(svc.Name, "Build successful.")
	return nil
}

// -----------------------------------------------------------------------------

// ShutdownTiers groups services in reverse topological dependency order (leaf tiers first,
// foundational tiers such as config-server and log-server last) so downstream services
// flush final shutdown telemetry before core sinks terminate.
func ShutdownTiers(services []*Service) [][]*Service {
	if len(services) == 0 {
		return nil
	}
	byName := make(map[string]*Service, len(services))
	for _, svc := range services {
		if svc != nil {
			byName[svc.Name] = svc
		}
	}

	memo := make(map[string]int, len(services))
	visiting := make(map[string]bool, len(services))
	var depthOf func(name string) int
	depthOf = func(name string) int {
		if d, ok := memo[name]; ok {
			return d
		}
		if visiting[name] {
			return 0
		}
		svc := byName[name]
		if svc == nil || len(svc.Deps) == 0 {
			memo[name] = 0
			return 0
		}
		visiting[name] = true
		maxDep := -1
		for _, dep := range svc.Deps {
			if _, exists := byName[dep]; !exists {
				continue
			}
			if d := depthOf(dep); d > maxDep {
				maxDep = d
			}
		}
		delete(visiting, name)
		d := maxDep + 1
		memo[name] = d
		return d
	}

	maxDepth := 0
	for _, svc := range services {
		if svc == nil {
			continue
		}
		if d := depthOf(svc.Name); d > maxDepth {
			maxDepth = d
		}
	}

	buckets := make([][]*Service, maxDepth+1)
	for _, svc := range services {
		if svc == nil {
			continue
		}
		d := memo[svc.Name]
		buckets[d] = append(buckets[d], svc)
	}

	tiers := make([][]*Service, 0, maxDepth+1)
	for d := maxDepth; d >= 0; d-- {
		if len(buckets[d]) > 0 {
			tiers = append(tiers, buckets[d])
		}
	}
	return tiers
}
