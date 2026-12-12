# 07_device_components: where the code differs from the package's text

**The host link's operations.** The package gives the host agent five
operations, the resources 1 to 5, and has it refuse every other resource.
It answers a sixth, drop, resource 6, which takes back what is queued for
the next boot, and refuses every resource from 7 on
([ADR 20](../adr/20-update-the-os-image-through-the-host-agents-own-checks-and-state.md)).
