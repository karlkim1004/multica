//go:build !darwin

package execenv

func cloneOrCopyCodexSkillFile(src, dst string) error {
	return copyFile(src, dst)
}
