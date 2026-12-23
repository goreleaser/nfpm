package rpm

import (
	"errors"
	"fmt"

	"github.com/goreleaser/nfpm/v2"
	"go.digitalxero.dev/rpm"
)

// rpmSenseScriptPost marks a dependency as Requires(post).
// https://github.com/rpm-software-management/rpm/blob/master/include/rpm/rpmds.h
const rpmSenseScriptPost = 1 << 10

// validateRelations rejects dependencies that cannot be parsed, so that source
// packages, whose spec holds them verbatim, fail like binary ones do.
func validateRelations(info *nfpm.Info) error {
	return errors.Join(
		validateRelationList("depends", info.Depends),
		validateRelationList("recommends", info.Recommends),
		validateRelationList("suggests", info.Suggests),
		validateRelationList("conflicts", info.Conflicts),
		validateRelationList("provides", info.Provides),
		validateRelationList("replaces", info.Replaces),
		validateRelationList("rpm.supplements", info.RPM.Supplements),
		validateRelationList("rpm.requires.post", info.RPM.Requires.Post),
	)
}

func validateRelationList(field string, items []string) error {
	for _, item := range items {
		if _, err := rpm.ParseRelation(item); err != nil {
			return fmt.Errorf("%s: %w", field, err)
		}
	}
	return nil
}

// applyRelations maps the nfpm dependency lists onto the package builder.
func applyRelations(b rpm.PackageBuilder, info *nfpm.Info) error {
	addAll := func(set rpm.RelationSetBuilder, items []string) {
		for _, item := range items {
			set.AddParsed(item)
		}
		set.Done()
	}

	addAll(b.Provides(), info.Provides)
	addAll(b.Requires(), info.Depends)
	addAll(b.Recommends(), info.Recommends)
	addAll(b.Obsoletes(), info.Replaces)
	addAll(b.Suggests(), info.Suggests)
	addAll(b.Supplements(), info.RPM.Supplements)
	addAll(b.Conflicts(), info.Conflicts)

	// Requires(post) dependencies carry the post-install scriptlet sense.
	for _, item := range info.RPM.Requires.Post {
		rel, err := rpm.ParseRelation(item)
		if err != nil {
			return err
		}
		b.Requires().
			With(rel.Name(), rel.Version(), rel.Sense()|rpm.SenseScriptPost).
			Done()
	}

	interpreters, err := scriptRequires(info)
	if err != nil {
		return err
	}
	for _, interpreter := range interpreters {
		b.Requires().With(interpreter, "", rpmSenseFindRequires).Done()
	}

	return nil
}
