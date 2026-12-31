package computer

func ownedSelectors(values []Selector) []Selector {
	out := append([]Selector(nil), values...)
	for i := range out {
		out[i] = ownedSelector(out[i])
	}
	return out
}

func ownedSelector(s Selector) Selector {
	if s.Visual != nil {
		v := *s.Visual
		s.Visual = &v
	}
	if len(s.NativePath) > 0 {
		s.NativePath = append([]uint32(nil), s.NativePath...)
	}
	if s.Backend != nil {
		b := *s.Backend
		if len(s.Backend.Fields) > 0 {
			b.Fields = make(map[string]string, len(s.Backend.Fields))
			for k, v := range s.Backend.Fields {
				b.Fields[k] = v
			}
		}
		s.Backend = &b
	}
	return s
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

func ownedReadback(rb *ActionReadback) *ActionReadback {
	if rb == nil {
		return nil
	}
	cp := *rb
	if rb.TargetValue != nil {
		v := *rb.TargetValue
		cp.TargetValue = &v
	}
	if rb.PreviousValue != nil {
		v := *rb.PreviousValue
		cp.PreviousValue = &v
	}
	if rb.ToggleState != nil {
		v := *rb.ToggleState
		cp.ToggleState = &v
	}
	if rb.PreviousToggleState != nil {
		v := *rb.PreviousToggleState
		cp.PreviousToggleState = &v
	}
	return &cp
}

func ownedReceipt(r Receipt) Receipt {
	r.Readback = ownedReadback(r.Readback)
	r.Timings = r.Timings.Clone()
	return r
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
		receipt := ownedReceipt(*r.Receipt)
		r.Receipt = &receipt
	}
	if r.Timing != nil {
		timing := *r.Timing
		r.Timing = &timing
	}
	if len(r.NativePath) > 0 {
		r.NativePath = append([]uint32(nil), r.NativePath...)
	}
	if len(r.LadderOrder) > 0 {
		r.LadderOrder = append([]int(nil), r.LadderOrder...)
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
