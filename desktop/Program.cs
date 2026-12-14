using System;
using System.IO;
using System.Management.Automation;
using System.Management.Automation.Runspaces;
using System.Threading;
using System.Windows.Forms;
using System.Reflection;

[assembly: AssemblyTitle("CLP — звонки и сообщения")]
[assembly: AssemblyProduct("CLP Desktop")]
[assembly: AssemblyVersion("0.10.0.0")]
[assembly: AssemblyFileVersion("0.10.0.4")]
[assembly: AssemblyInformationalVersion("0.10.0-rc.4")]

namespace CLPDesktop
{
    internal static class Program
    {
        [STAThread]
        private static int Main(string[] args)
        {
            string directory = AppDomain.CurrentDomain.BaseDirectory;
            string script = Path.Combine(directory, "CLP_DESKTOP.ps1");
            if (!File.Exists(script) || !File.Exists(Path.Combine(directory, "CLP_DESKTOP.xaml")) || !File.Exists(Path.Combine(directory, "clp.exe")))
            {
                MessageBox.Show("Не хватает файлов приложения. Распакуйте весь архив CLP в одну папку и запустите CLP-Desktop.exe снова.", "CLP — звонки",
                    MessageBoxButtons.OK, MessageBoxIcon.Error);
                return 1;
            }

            try
            {
                Directory.SetCurrentDirectory(directory);
                Environment.SetEnvironmentVariable("CLP_DESKTOP_DIR", directory);
                if (args.Length > 0 && args[0] == "--self-check")
                    Environment.SetEnvironmentVariable("CLP_DESKTOP_SELF_CHECK", "1");
                using (Runspace runspace = RunspaceFactory.CreateRunspace())
                {
                    runspace.ApartmentState = ApartmentState.STA;
                    runspace.ThreadOptions = PSThreadOptions.UseCurrentThread;
                    runspace.Open();
                    using (PowerShell shell = PowerShell.Create())
                    {
                        shell.Runspace = runspace;
                        shell.AddScript(File.ReadAllText(script));
                        shell.Invoke();
                        if (shell.InvocationStateInfo.State == PSInvocationState.Failed)
                        {
                            string message = shell.Streams.Error.Count > 0
                                ? shell.Streams.Error[0].ToString() : "Неизвестная ошибка приложения.";
                            MessageBox.Show(message, "CLP — звонки", MessageBoxButtons.OK, MessageBoxIcon.Error);
                            return 1;
                        }
                    }
                }
                return 0;
            }
            catch (Exception error)
            {
                MessageBox.Show(error.Message, "CLP — звонки", MessageBoxButtons.OK, MessageBoxIcon.Error);
                return 1;
            }
        }
    }
}
