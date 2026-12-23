package meta

// Hooks for the external wire conformance test (package meta_test, in this
// directory): it needs the backend matrix and the store-level batteries, and
// it has to import internal/refs to stand up the real server — which this
// package's own tests cannot, since refs imports meta.
var (
	OpenersForTest   = metaOpeners
	RunConformance   = runMetaConformance
	RunStagedPacks   = runStagedPacks
	RunBranchRules   = runBranchRuleConformance
	RunRenameFence   = runRenameFence
	RunRepoHierarchy = runRepoHierarchy
)
