// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cmd

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/Azure/azure-storage-fuse/v2/common"
	"github.com/Azure/azure-storage-fuse/v2/common/log"

	"github.com/spf13/cobra"
)

var unmountCmd = &cobra.Command{
	Use:        "unmount <mount path>",
	Short:      "Unmount Blobfuse2",
	Long:       "Unmount Blobfuse2",
	SuggestFor: []string{"unmount", "unmnt"},
	Args:       cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		lazy, _ := cmd.Flags().GetBool("lazy")
		if strings.Contains(args[0], "*") {
			mntPathPrefix := args[0]

			lstMnt, _ := common.ListMountPoints()
			for _, mntPath := range lstMnt {
				match, _ := regexp.MatchString(mntPathPrefix, mntPath)
				if match {
					err := unmountBlobfuse2(mntPath, lazy, false)
					if err != nil {
						return fmt.Errorf("failed to unmount %s [%s]", mntPath, err.Error())
					}
				}
			}
		} else {
			err := unmountBlobfuse2(args[0], lazy, false)
			if err != nil {
				return err
			}
		}

		return nil
	},
	ValidArgsFunction: func(_ *cobra.Command, _ []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		if toComplete == "" {
			mntPts, _ := common.ListMountPoints()
			return mntPts, cobra.ShellCompDirectiveNoFileComp
		}
		return nil, cobra.ShellCompDirectiveDefault
	},
}

// Attempts to unmount the directory and returns nil if the operation succeeded.
func unmountBlobfuse2(mntPath string, lazy bool, silent bool) error {
	if err := common.UnmountFuse(mntPath, lazy); err != nil {
		log.Err("unmountBlobfuse2 : %s", err.Error())
		return err
	}

	log.Info("unmountBlobfuse2 : successfully unmounted %s", mntPath)
	if !silent {
		fmt.Println("Successfully unmounted", mntPath)
	}
	return nil
}

func init() {
	rootCmd.AddCommand(unmountCmd)
	unmountCmd.AddCommand(umntAllCmd)

	unmountCmd.PersistentFlags().BoolP("lazy", "z", false, "Use lazy unmount")
}
