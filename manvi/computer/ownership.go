package computer

func ownedSelectors(values []Selector) []Selector {
	out := append([]Selector(nil), values...)
	for i := range out {
		if out[i].Visual != nil {
			v := *out[i].Visual
			out[i].Visual = &v
		}
	}
	return out
}

func ownedAction(a Action) Action {
	if a.Text != nil {
		v := *a.Text
		a.Text = &v
	}
	if a.X != nil {
		v := *a.X
		a.X = &v
	}
	if a.Y != nil {
		v := *a.Y
		a.Y = &v
	}
	if a.ScrollY != nil {
		v := *a.ScrollY
		a.ScrollY = &v
	}
	if len(a.Modifiers) > 0 {
		a.Modifiers = append([]string(nil), a.Modifiers...)
	}
	if len(a.Argv) > 0 {
		a.Argv = append([]string(nil), a.Argv...)
	}
	for _, field := range []**string{&a.Script, &a.Interpreter, &a.WorkingDir, &a.Origin} {
		if *field != nil {
			v := **field
			*field = &v
		}
	}
	if a.TimeoutMS != nil {
		v := *a.TimeoutMS
		a.TimeoutMS = &v
	}
	return a
}

func ownedRecord(r Record) Record {
	if r.Observation != nil {
		o := ownedObservation(*r.Observation)
		r.Observation = &o
	}
	if r.Event != nil {
		e := *r.Event
		e.Observation = e.Observation.Clone()
		e.Timings = e.Timings.Clone()
		r.Event = &e
	}
	if r.Receipt != nil {
		receipt := *r.Receipt
		receipt.Timings = receipt.Timings.Clone()
		r.Receipt = &receipt
	}
	if r.Timing != nil {
		timing := *r.Timing
		r.Timing = &timing
	}
	if r.Script != nil {
		script := *r.Script
		if script.EnvKeys != nil {
			script.EnvKeys = append([]string(nil), script.EnvKeys...)
		}
		if script.RiskFactors != nil {
			script.RiskFactors = append([]string(nil), script.RiskFactors...)
		}
		r.Script = &script
	}
	return r
}
