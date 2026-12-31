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
	return r
}
