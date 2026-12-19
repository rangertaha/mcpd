package store

type Store struct{}

func (*Store) GetPlan()       {}
func (*Store) Delete()        {}
func (*Store) Gone()          {}
func (*Store) Save()          {}
func (*Store) String() string { return "" }
func Parse() int              { return 0 }
