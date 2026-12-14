package kernel

// The rule sets a change can replace live are held in atomic pointers:
// these read the version in force.

func (a *App) cal() *Calendar            { return a.calendar.Load() }
func (a *App) ladder() *EscalationRules  { return a.esc.Load() }
func (a *App) joinerRules() *JoinerRules { return a.joiners.Load() }
func (a *App) msRules() *MilestoneRules  { return a.milestones.Load() }
