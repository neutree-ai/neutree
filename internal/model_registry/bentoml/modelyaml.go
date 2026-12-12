package bentoml

import (
	"fmt"
	"strings"
	"time"

	"github.com/docker/go-units"
	"github.com/pkg/errors"
	"gopkg.in/yaml.v3"
)

func formatCreationTime(now time.Time) string {
	now = now.UTC()

	return fmt.Sprintf("%s.%06d+00:00", now.Format("2006-01-02T15:04:05"), now.Nanosecond()/1e3)
}

// modelYAMLMode selects how an existing model.yaml is treated.
type modelYAMLMode int

const (
	// refreshModelYAML is what CLI packing has always done: stamp name, version,
	// size and creation time over whatever was there.
	refreshModelYAML modelYAMLMode = iota
	// completeModelYAML only fills what is missing. A pushed archive already
	// carries the creation_time and size that finalize compares against.
	completeModelYAML
)

// renderModelYAML builds the model.yaml for a version and returns it both
// parsed and encoded. existing is nil when the directory has none; an
// unparseable one is an error left to the caller.
func renderModelYAML(existing []byte, name, version string, size int64, now time.Time,
	mode modelYAMLMode) (*ModelYAML, []byte, error) {
	var y ModelYAML

	if existing == nil {
		if err := FillMinimalModelYAML(&y, name, version, name, size); err != nil {
			return nil, nil, err
		}

		y.CreationTime = formatCreationTime(now)

		return marshalModelYAML(&y)
	}

	if err := yaml.Unmarshal(existing, &y); err != nil {
		return nil, nil, errors.Wrap(err, "invalid model.yaml")
	}

	switch mode {
	case refreshModelYAML:
		y.CreationTime = formatCreationTime(now)
		y.Size = units.HumanSize(float64(size))
		y.Name = name
		y.Version = version
	case completeModelYAML:
		if y.CreationTime == "" {
			y.CreationTime = formatCreationTime(now)
		}

		if y.Size == "" {
			y.Size = units.HumanSize(float64(size))
		}

		if !strings.EqualFold(y.Name, name) {
			y.Name = name
		}

		if !strings.EqualFold(y.Version, version) {
			y.Version = version
		}
	}

	return marshalModelYAML(&y)
}

func marshalModelYAML(y *ModelYAML) (*ModelYAML, []byte, error) {
	data, err := yaml.Marshal(y)
	if err != nil {
		return nil, nil, err
	}

	return y, data, nil
}
