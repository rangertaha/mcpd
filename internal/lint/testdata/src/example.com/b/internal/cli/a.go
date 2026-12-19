package cli // want `boundary_allowlist.txt is stale: internal/cli/a.go \(\*store.Store\).Gone allows 2, 0 left`

import "example.com/internal/store"

func calls(st *store.Store) {
	st.GetPlan()      // allowed once by the test allowlist
	st.Delete()       // want `direct call to \(\*store.Store\).Delete from a front end \(1 here, 0 allowed\)`
	_ = st.String()   // rendering is fine
	_ = store.Parse() // want `direct call to store.Parse`
}

func twice(st *store.Store) {
	st.Save() // want `direct call to \(\*store.Store\).Save from a front end \(2 here, 1 allowed\)`
	st.Save() // want `direct call to \(\*store.Store\).Save from a front end \(2 here, 1 allowed\)`
}
