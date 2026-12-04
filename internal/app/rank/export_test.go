package rank

// FoldTwins exposes the unexported Turkish-aware dedupe key set to rank_test.
var FoldTwins = foldTwins

// ServiceImpl and NewServiceImpl expose the concrete service to rank_test, whose
// fixtures need infra packages that package rank cannot import.
type ServiceImpl = service

// NewServiceImpl is newService.
var NewServiceImpl = newService
