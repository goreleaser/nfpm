package rpm

import (
	"slices"
	"strings"

	"github.com/goreleaser/nfpm/v2"
	"go.digitalxero.dev/rpm"
)

// rpmSenseScriptPost marks a dependency as Requires(post).
// https://github.com/rpm-software-management/rpm/blob/master/include/rpm/rpmds.h
const rpmSenseScriptPost = 1 << 10

func isRichDependency(dep string) bool {
	return strings.HasPrefix(strings.TrimSpace(dep), "(")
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

	// Like rpmbuild, so that an rpm without rich dependencies refuses the package.
	mayBeRich := slices.Concat(info.Depends, info.Recommends, info.Suggests, info.Conflicts,
		info.RPM.Supplements, info.RPM.Requires.Post)
	if slices.ContainsFunc(mayBeRich, isRichDependency) {
		b.Requires().
			With("rpmlib(RichDependencies)", "4.12.0-1", rpm.SenseRPMLIB|rpm.SenseLessEqual).
			Done()
	}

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
