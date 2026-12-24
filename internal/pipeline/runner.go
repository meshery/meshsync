package pipeline

// Request carries accumulated stage output from one pipeline step/stage to the next.
type Request struct {
	Data any
}

// Result holds a step or stage outcome and optional output data passed downstream.
type Result struct {
	Error error
	Data  any
}

// Step represents a single executable unit in a pipeline Stage.
type Step interface {
	Exec(request *Request) *Result
	Cancel() error
}

// Stage groups ordered discovery steps executed sequentially within a Pipeline run.
type Stage struct {
	Name  string
	Steps []Step
}

// AddStep appends one or more steps to st.
func (st *Stage) AddStep(steps ...Step) {
	if st == nil {
		return
	}
	st.Steps = append(st.Steps, steps...)
}

func (st *Stage) run(request *Request) *Result {
	if st == nil || len(st.Steps) == 0 {
		return &Result{Error: ErrEmptyPipeline("stage has no steps")}
	}
	if request == nil {
		request = &Request{}
	}

	res := &Result{}
	ran := false
	for _, step := range st.Steps {
		if step == nil {
			continue
		}
		ran = true
		res = step.Exec(request)
		if res == nil {
			res = &Result{}
		}
		if res.Error != nil {
			return res
		}
		request.Data = res.Data
	}
	if !ran {
		return &Result{Error: ErrEmptyPipeline("stage has no non-nil steps")}
	}
	return res
}

// Pipeline executes discovery stages sequentially using isolated per-run state.
type Pipeline struct {
	Name   string
	Stages []*Stage
}

// AddStage appends one or more stages to p.
func (p *Pipeline) AddStage(stages ...*Stage) {
	if p == nil {
		return
	}
	p.Stages = append(p.Stages, stages...)
}

// Run executes each stage in order, passing Result.Data forward and stopping on the first error.
func (p *Pipeline) Run() *Result {
	if p == nil || len(p.Stages) == 0 {
		return &Result{Error: ErrEmptyPipeline("pipeline has no stages")}
	}

	request := &Request{}
	result := &Result{}
	ran := false
	for _, stage := range p.Stages {
		if stage == nil {
			continue
		}
		ran = true
		result = stage.run(request)
		if result == nil {
			result = &Result{}
		}
		if result.Error != nil {
			return result
		}
		request.Data = result.Data
	}
	if !ran {
		return &Result{Error: ErrEmptyPipeline("pipeline has no non-nil stages")}
	}
	return result
}
