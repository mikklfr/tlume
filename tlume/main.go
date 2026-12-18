package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/schollz/progressbar/v3"

	"github.com/aktech/tlume/tlume/internal/lume"
	"github.com/aktech/tlume/tlume/internal/tartoci"
)

func main() {
	log.SetOutput(os.Stdout)
	log.SetFlags(log.Ldate | log.Ltime | log.Lshortfile)

	var (
		diskSizeStr string
		concurrency int
		insecure    bool
		force       bool
	)
	flag.StringVar(&diskSizeStr, "disk-size", "", "Disk size with unit suffix: e.g., 100GB, 2TB (default: auto-detected for OCI images, 85GB for local Tart VMs)")
	flag.IntVar(&concurrency, "concurrency", 4, "Number of concurrent chunk downloads for OCI images")
	flag.BoolVar(&insecure, "insecure", false, "Allow pulling OCI images from insecure/HTTP registries")
	flag.BoolVar(&force, "force", false, "Overwrite destination Lume VM directory if it already exists")

	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, `Usage:
  tlume [options] <tart_vm_name>
  tlume [options] <oci_image_ref> [lume_vm_name]

Examples:
  tlume macos-ventura
  tlume ghcr.io/cirruslabs/macos-sequoia-base:latest
  tlume ghcr.io/cirruslabs/macos-sequoia-base:latest my-sequoia

Options:
`)
		flag.PrintDefaults()
	}

	flag.Parse()
	args := flag.Args()

	if len(args) < 1 || len(args) > 2 {
		flag.Usage()
		os.Exit(1)
	}

	var explicitDiskSize int64
	if diskSizeStr != "" {
		parsed, err := lume.ParseDiskSize(diskSizeStr)
		if err != nil {
			log.Fatalf("Error parsing disk size: %v", err)
		}
		explicitDiskSize = parsed
	}

	homeDir, err := os.UserHomeDir()
	if err != nil {
		log.Fatal("Error: Unable to determine home directory", err)
	}

	source := args[0]
	localTartPath := filepath.Join(homeDir, ".tart", "vms", source)
	isRemote := tartoci.IsRemoteRef(source)
	if !isRemote {
		if _, err := os.Stat(localTartPath); err != nil && len(args) == 2 {
			// Two positional args with no local VM: treat first arg as OCI ref.
			isRemote = true
		}
	}

	if isRemote {
		vmName := tartoci.DefaultVMName(source)
		if len(args) == 2 {
			vmName = args[1]
		}
		if err := cloneRemoteToLume(homeDir, source, vmName, explicitDiskSize, concurrency, insecure, force); err != nil {
			log.Fatalf("Error cloning Tart OCI image: %v", err)
		}
		return
	}

	if len(args) != 1 {
		flag.Usage()
		os.Exit(1)
	}

	diskSizeBytes := explicitDiskSize
	if diskSizeBytes == 0 {
		diskSizeBytes, err = lume.ParseDiskSize(lume.DefaultLocalDiskSize)
		if err != nil {
			log.Fatalf("Error parsing default disk size: %v", err)
		}
	}

	if err := convertLocalTartVM(homeDir, source, diskSizeBytes); err != nil {
		log.Fatalf("Error converting local Tart VM: %v", err)
	}
}

func cloneRemoteToLume(
	homeDir string,
	imageRef string,
	vmName string,
	explicitDiskSize int64,
	concurrency int,
	insecure bool,
	force bool,
) error {
	if vmName == "" || vmName == "." || vmName == ".." || filepath.Base(vmName) != vmName {
		return fmt.Errorf("invalid destination VM name %q", vmName)
	}

	lumeRoot := filepath.Join(homeDir, ".lume")
	lumeMachinePath := filepath.Join(lumeRoot, vmName)

	if _, err := os.Stat(lumeMachinePath); err == nil {
		if !force {
			return fmt.Errorf("destination %s already exists (pass -force to overwrite)", lumeMachinePath)
		}
	} else if !os.IsNotExist(err) {
		return err
	}

	if err := os.MkdirAll(lumeRoot, 0755); err != nil {
		return fmt.Errorf("creating %s: %w", lumeRoot, err)
	}

	stagingDir, err := os.MkdirTemp(lumeRoot, fmt.Sprintf(".%s.tmp-*", vmName))
	if err != nil {
		return fmt.Errorf("creating staging directory: %w", err)
	}
	cleanupStaging := true
	defer func() {
		if cleanupStaging {
			_ = os.RemoveAll(stagingDir)
		}
	}()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	log.Printf("Pulling Tart OCI image %s directly into Lume VM %q...", imageRef, vmName)

	var bar *progressbar.ProgressBar
	res, err := tartoci.Pull(ctx, imageRef, stagingDir, tartoci.PullOptions{
		Concurrency: concurrency,
		Insecure:    insecure,
		Progress: tartoci.ProgressCallbacks{
			OnStart: func(totalDownloadBytes int64, totalChunks int, skippedZeroChunks int) {
				if skippedZeroChunks > 0 {
					log.Printf("Manifest has %d disk chunks (%d all-zero chunks skipped via sparse file)", totalChunks, skippedZeroChunks)
				} else {
					log.Printf("Manifest has %d disk chunks", totalChunks)
				}
				bar = progressbar.DefaultBytes(totalDownloadBytes, "Pulling...")
			},
			OnBytes: func(n int64) {
				if bar != nil {
					_ = bar.Add64(n)
				}
			},
		},
	})
	if bar != nil {
		_ = bar.Finish()
		fmt.Println()
	}
	if err != nil {
		return err
	}

	diskSizeBytes := explicitDiskSize
	if diskSizeBytes == 0 {
		diskSizeBytes = res.DiskSizeBytes
	}
	if diskSizeBytes == 0 {
		diskSizeBytes, err = lume.ParseDiskSize(lume.DefaultLocalDiskSize)
		if err != nil {
			return err
		}
	}

	sizeInGB := float64(diskSizeBytes) / (1024 * 1024 * 1024)
	log.Printf("Converting Tart config to Lume format (disk size: %.2f GB / %d bytes)...", sizeInGB, diskSizeBytes)

	lumeConfigBytes, err := lume.ConvertTartConfig(res.ConfigJSON, lume.ConvertOptions{
		DiskSizeBytes:  diskSizeBytes,
		GenerateNewMAC: true,
	})
	if err != nil {
		return err
	}

	if err := os.WriteFile(filepath.Join(stagingDir, "config.json"), lumeConfigBytes, 0644); err != nil {
		return fmt.Errorf("writing Lume config.json: %w", err)
	}

	if force {
		if err := os.RemoveAll(lumeMachinePath); err != nil {
			return fmt.Errorf("removing existing %s: %w", lumeMachinePath, err)
		}
	}

	if err := os.Rename(stagingDir, lumeMachinePath); err != nil {
		return fmt.Errorf("moving VM into %s: %w", lumeMachinePath, err)
	}
	cleanupStaging = false

	log.Printf("Successfully cloned %s directly to %s", imageRef, lumeMachinePath)
	return nil
}

func convertLocalTartVM(homeDir string, machineName string, diskSizeBytes int64) error {
	lumeConfigPath := filepath.Join(homeDir, ".lume", machineName, "config.json")
	tartConfigPath := filepath.Join(homeDir, ".tart", "vms", machineName, "config.json")

	lumeMachinePath := filepath.Join(homeDir, ".lume", machineName)
	tartMachinePath := filepath.Join(homeDir, ".tart", "vms", machineName)

	log.Println("Copying machine from Tart to Lume...")
	if err := copyDirWithProgress(tartMachinePath, lumeMachinePath); err != nil {
		return fmt.Errorf("copying machine from Tart to Lume: %w", err)
	}

	log.Println("Reading Tart config...")
	tartData, err := os.ReadFile(tartConfigPath)
	if err != nil {
		return fmt.Errorf("reading Tart config: %w", err)
	}

	sizeInGB := float64(diskSizeBytes) / (1024 * 1024 * 1024)
	log.Printf("Setting disk size to %.2f GB (%d bytes) - required for Lume config as Tart doesn't specify disk size",
		sizeInGB, diskSizeBytes)

	updatedLumeData, err := lume.ConvertTartConfig(tartData, lume.ConvertOptions{
		DiskSizeBytes:  diskSizeBytes,
		GenerateNewMAC: false,
	})
	if err != nil {
		return err
	}

	if err := os.WriteFile(lumeConfigPath, updatedLumeData, 0644); err != nil {
		return fmt.Errorf("writing updated Lume config: %w", err)
	}

	log.Println("Lume config updated successfully!")
	log.Printf("Successfully copied machine from %s to %s and updated config\n", tartMachinePath, lumeMachinePath)
	return nil
}

// copyDirWithProgress copies the contents of one directory to another with a real-time progress bar
func copyDirWithProgress(src string, dst string) error {
	srcInfo, err := os.Stat(src)
	if err != nil {
		return err
	}

	if err := os.MkdirAll(dst, srcInfo.Mode()); err != nil {
		return err
	}

	dirEntries, err := os.ReadDir(src)
	if err != nil {
		return err
	}

	var totalSize int64
	for _, entry := range dirEntries {
		info, err := os.Stat(filepath.Join(src, entry.Name()))
		if err == nil && !entry.IsDir() {
			totalSize += info.Size()
		}
	}

	bar := progressbar.DefaultBytes(totalSize, "Copying...")

	for _, entry := range dirEntries {
		srcPath := filepath.Join(src, entry.Name())
		dstPath := filepath.Join(dst, entry.Name())

		if entry.IsDir() {
			if err := copyDirWithProgress(srcPath, dstPath); err != nil {
				return err
			}
		} else {
			if err := copyFileWithProgress(srcPath, dstPath, bar); err != nil {
				return err
			}
		}
	}

	return nil
}

// copyFileWithProgress copies a file from src to dst and updates progress bar in real-time
func copyFileWithProgress(src string, dst string, bar *progressbar.ProgressBar) error {
	srcFile, err := os.Open(src)
	if err != nil {
		return err
	}
	defer srcFile.Close()
	dstFile, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer dstFile.Close()

	buf := make([]byte, 1024*1024) // 1MB buffer for large file copying
	for {
		n, err := srcFile.Read(buf)
		if n > 0 {
			_, writeErr := dstFile.Write(buf[:n])
			if writeErr != nil {
				return writeErr
			}
			_ = bar.Add(n)
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
	}

	return nil
}
