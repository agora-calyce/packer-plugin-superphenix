package builder

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/agora-calyce/packer-plugin-superphenix/internal/client"
	"github.com/hashicorp/packer-plugin-sdk/multistep"
	packersdk "github.com/hashicorp/packer-plugin-sdk/packer"
)

// finishSteps runs once the provisioners are done. Sysprep must come after stepFinalizeWindows (it needs the WinRM
// session, which /generalize cuts by removing the network adapter) and before stepStop (it shuts the VM down itself).
func finishSteps() []multistep.Step {
	return []multistep.Step{stepFinalizeWindows{}, stepSysprepWindows{}, &stepStop{}, &stepDropISO{}}
}

// sysprepLaunch returns the PowerShell that registers and starts a one-shot task running Sysprep: the WinRM command
// returns once the task runs, before the adapter disappears. The unattend path goes inside the task's argument string.
// The task runs as the build account (the identity of the WinRM session), not SYSTEM: Microsoft does not support Sysprep
// as SYSTEM on Windows 11 24H2 / Server 2025 (XAML packages not registered). S4U = no logged-on session needed and no
// password stored in the image. A task that does not start would otherwise only show at sysprep_timeout.
// The (trigger-less) PackerSysprep task is removed at the image's first boot by the finalizeScript startup task.
// ponytail: without winrm_final_username there is no such task, so PackerSysprep stays in the image, harmless.
func sysprepLaunch(unattend string) string {
	args := "/generalize /oobe /shutdown /quiet"
	if unattend != "" {
		args += ` /unattend:"` + unattend + `"`
	}
	return strings.Join([]string{
		"$ErrorActionPreference = 'Stop'",
		"$p = New-ScheduledTaskPrincipal -UserId ([Security.Principal.WindowsIdentity]::GetCurrent().Name) -LogonType S4U -RunLevel Highest",
		"Register-ScheduledTask -TaskName PackerSysprep -Principal $p -Force " +
			`-Action (New-ScheduledTaskAction -Execute "$env:windir\System32\Sysprep\sysprep.exe" -Argument ` + psq(args) + ") | Out-Null",
		"Start-ScheduledTask -TaskName PackerSysprep",
		"for ($i = 0; $i -lt 20 -and (Get-ScheduledTask -TaskName PackerSysprep).State -ne 'Running'; $i++) { Start-Sleep 1 }",
		"if ((Get-ScheduledTask -TaskName PackerSysprep).State -ne 'Running') { throw ('the PackerSysprep task is not running, " +
			"last result 0x{0:X}' -f (Get-ScheduledTaskInfo -TaskName PackerSysprep).LastTaskResult) }",
	}, "; ")
}

// encodePS encodes a script for powershell -EncodedCommand (base64 of UTF-16LE): no quoting to get wrong.
func encodePS(script string) string {
	u := utf16.Encode([]rune(script))
	b := make([]byte, 0, 2*len(u))
	for _, r := range u {
		b = append(b, byte(r), byte(r>>8))
	}
	return base64.StdEncoding.EncodeToString(b)
}

// stepSysprepWindows runs Sysprep when `sysprep` is set, then waits for the shutdown it triggers.
type stepSysprepWindows struct{}

func (stepSysprepWindows) Run(ctx context.Context, state multistep.StateBag) multistep.StepAction {
	c := state.Get("config").(*Config)
	if !c.Sysprep {
		return multistep.ActionContinue
	}
	ui := state.Get("ui").(packersdk.Ui)
	comm := state.Get("communicator").(packersdk.Communicator)
	ui.Say("Running Sysprep (the VM shuts down by itself)...")

	var out bytes.Buffer
	cmd := &packersdk.RemoteCmd{
		Command: "powershell -NoProfile -ExecutionPolicy Bypass -EncodedCommand " + encodePS(sysprepLaunch(c.SysprepUnattend)),
		Stdout:  &out, Stderr: &out,
	}
	if err := cmd.RunWithUi(ctx, comm, ui); err != nil {
		return fail(state, fmt.Errorf("launching Sysprep: %w", err))
	}
	if cmd.ExitStatus() != 0 {
		return fail(state, fmt.Errorf("launching Sysprep failed (exit %d): %s", cmd.ExitStatus(), strings.TrimSpace(out.String())))
	}

	wctx, cancel := context.WithTimeout(ctx, c.SysprepTimeout)
	defer cancel()
	api, id := state.Get("client").(*client.Client), state.Get("instance_id").(string)
	if err := api.WaitStopped(wctx, id, 2*time.Second); err != nil {
		if ctx.Err() != nil {
			return fail(state, ctx.Err())
		}
		return fail(state, fmt.Errorf("waiting for Sysprep to shut the VM down (sysprep_timeout %s; the VM has no network, check "+
			`C:\Windows\System32\Sysprep\Panther\setupact.log on it): %w`, c.SysprepTimeout, err))
	}
	return multistep.ActionContinue
}
func (stepSysprepWindows) Cleanup(multistep.StateBag) {}
