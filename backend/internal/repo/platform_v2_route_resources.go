package repo

import "sync"

type platformV2Route struct{ actionType, method, path string }

var platformV2SharedRoutes = sync.OnceValue(func() map[platformV2Route][]string {
	keys := map[int64]string{}
	for _, resource := range seedResources() {
		keys[resource.ID] = resource.ResourceKey
	}
	routes := map[platformV2Route][]string{}
	for _, action := range platformV2Actions() {
		if key := keys[action.ResourceID]; key != "" {
			route := platformV2Route{action.ActionType, action.Methods, action.ActionValue}
			routes[route] = append(routes[route], key)
		}
	}
	for route, resources := range routes {
		if len(resources) < 2 {
			delete(routes, route)
		}
	}
	return routes
})

// PlatformV2SharedRouteResources returns the resources of a Platform v2 route
// that the contract publishes for more than one resource (capability
// discovery). sys_resource_action is unique per route and keeps only the
// resource seeded last, so the published list is the authority for these routes.
func PlatformV2SharedRouteResources(actionType, method, path string) []string {
	return platformV2SharedRoutes()[platformV2Route{actionType, method, path}]
}
