import { notFound } from "next/navigation";
import { Header, SiteNav } from "@/components/Site";
import { LiveJob } from "@/components/LiveJob";
import { loadJob } from "@/lib/server-api";

export const dynamic = "force-dynamic";
export default async function JobPage({ params }: { params: Promise<{ id: string }> }) {
  const { id } = await params;
  const job = await loadJob(id);
  if (!job) notFound();
  return <><Header><SiteNav /></Header><LiveJob initial={job} /></>;
}
